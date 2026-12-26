package main

// DASH/MPD 下载 + 合并引擎（与 HLS 链路同构）。
// 流程：解析 MPD → 选最高码率轨道 → 并发下载 init + 分片 → 按序拼成 fmp4 →
// ffmpeg -c copy 重封装为普通 mp4（+faststart）。
// 复用 hlsfetch.go 的 fetchText/downloadToFile/ffmpegBin 与 FetchProgress。

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/robertpanvip/vidpeek/sniffer"
)

// ResolveDASH 抓 MPD 并解析出最高码率轨道的分片列表。
func ResolveDASH(mpdURL string, timeout time.Duration) (sniffer.DASHResult, error) {
	return ResolveDASHCtx(context.Background(), mpdURL, timeout)
}

// ResolveDASHCtx 同 ResolveDASH，ctx 取消时中断。
func ResolveDASHCtx(ctx context.Context, mpdURL string, timeout time.Duration) (sniffer.DASHResult, error) {
	if timeout <= 0 {
		timeout = 12 * time.Second
	}
	client := &http.Client{Timeout: timeout}
	text, finalURL, err := fetchTextCtx(ctx, client, mpdURL, sniffer.ScopedHeadersFor(mpdURL, sniffer.GlobalHeaders()))
	if err != nil {
		return sniffer.DASHResult{}, err
	}
	return sniffer.ParseMPD(text, finalURL)
}

// FetchDASH 下载并合并 DASH 到本地文件。cb 回投进度（与 FetchHLS 同构）。
func FetchDASH(mpdURL, dest string, threads int, cb func(FetchProgress)) {
	FetchDASHCtx(context.Background(), mpdURL, dest, threads, cb)
}

// FetchDASHCtx 同 FetchDASH：ctx 由 beginMediaTask 提供，CancelFetch 取消后
// 下载/合并中断，进度回投停止（canceled 只发一次）。
func FetchDASHCtx(ctx context.Context, mpdURL, dest string, threads int, cb func(FetchProgress)) {
	if threads < 1 {
		threads = 8
	}
	emit := func(p FetchProgress) {
		if cb != nil {
			cb(p)
		}
	}
	emit(FetchProgress{State: "running", Percent: 0, LoadedText: "解析 MPD…"})

	res, err := ResolveDASHCtx(ctx, mpdURL, 15*time.Second)
	if err != nil {
		emit(progressForCancel(ctx, err))
		return
	}
	if len(res.Segments) == 0 {
		emit(FetchProgress{State: "error", ErrMsg: "MPD 无分片"})
		return
	}

	tmpDir, err := os.MkdirTemp("", "vidpeek-dash-*")
	if err != nil {
		emit(FetchProgress{State: "error", ErrMsg: err.Error()})
		return
	}
	defer os.RemoveAll(tmpDir)

	// 收集下载项：init（若有）+ 分片，按本地文件名排序保证拼接顺序。
	type dlItem struct {
		url  string
		name string // 形如 000000.init / 000001.seg
	}
	var items []dlItem
	if res.InitURL != "" {
		items = append(items, dlItem{res.InitURL, "000000.init"})
	}
	for i, u := range res.Segments {
		items = append(items, dlItem{u, fmt.Sprintf("%06d.seg", i+1)})
	}
	if len(items) > maxHLSItems {
		emit(FetchProgress{State: "error", ErrMsg: fmt.Sprintf("MPD 分片过多（%d > %d），疑似列表异常，已中止", len(items), maxHLSItems)})
		return
	}

	// 固定 worker pool（与 HLS 同口径）：goroutine 数 = threads。
	var done int64
	var firstErr atomic.Value
	client := &http.Client{Timeout: 30 * time.Second}
	jobs := make(chan dlItem)
	var wg sync.WaitGroup
	for w := 0; w < threads; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for it := range jobs {
				if ctx.Err() != nil {
					continue
				}
				local := filepath.Join(tmpDir, it.name)
				// 按分片目标域过滤凭据：第三方 CDN 不带源站 Cookie。
				if err := downloadToFileCtx(ctx, client, it.url, local, sniffer.ScopedHeadersFor(it.url, sniffer.GlobalHeaders())); err != nil && ctx.Err() == nil {
					if firstErr.Load() == nil {
						firstErr.Store(err)
					}
				}
				n := atomic.AddInt64(&done, 1)
				if ctx.Err() == nil {
					emit(FetchProgress{
						State:      "running",
						Percent:    float64(n) / float64(len(items)) * 85,
						Speed:      "并发下载",
						LoadedText: fmt.Sprintf("分片 %d/%d", n, len(items)),
					})
				}
			}
		}()
	}
	for _, it := range items {
		jobs <- it
	}
	close(jobs)
	wg.Wait()
	if ctx.Err() != nil {
		emit(FetchProgress{State: "canceled", ErrMsg: "已取消"})
		return
	}
	if e := firstErr.Load(); e != nil {
		emit(FetchProgress{State: "error", ErrMsg: fmt.Sprintf("分片下载失败: %v", e)})
		return
	}

	// 按文件名顺序拼接为单个 fmp4（init + 分片字节流）。
	names := make([]string, 0, len(items))
	for _, it := range items {
		names = append(names, it.name)
	}
	sort.Strings(names)
	combined := filepath.Join(tmpDir, "combined.mp4")
	if err := concatFiles(names, tmpDir, combined); err != nil {
		emit(FetchProgress{State: "error", ErrMsg: err.Error()})
		return
	}

	emit(FetchProgress{State: "running", Percent: 88, LoadedText: "正在合并分片…"})
	bin, err := ffmpegBin()
	if err != nil {
		emit(FetchProgress{State: "error", ErrMsg: err.Error()})
		return
	}
	_ = os.Remove(dest)
	cmd := exec.CommandContext(ctx, bin,
		"-i", combined,
		"-c", "copy",
		"-movflags", "+faststart",
		"-y", dest,
	)
	cmd.SysProcAttr = noWindowAttr()
	var ffErr strings.Builder
	cmd.Stdout = io.Discard
	cmd.Stderr = &ffErr
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			emit(FetchProgress{State: "canceled", ErrMsg: "已取消"})
			return
		}
		emit(FetchProgress{State: "error", ErrMsg: fmt.Sprintf("ffmpeg 合并失败: %v | %s", err, strings.TrimSpace(ffErr.String()))})
		return
	}
	if st, err := os.Stat(dest); err != nil || st.Size() == 0 {
		emit(FetchProgress{State: "error", ErrMsg: "合并结果为空"})
		return
	}
	emit(FetchProgress{State: "done", Percent: 100, Speed: "", LoadedText: "DASH 已合并为本地 MP4"})
}

// concatFiles 按给定顺序（文件名）把多个文件字节拼接到 dest。
func concatFiles(names []string, dir, dest string) error {
	out, err := os.Create(dest)
	if err != nil {
		return err
	}
	defer out.Close()
	for _, name := range names {
		f, err := os.Open(filepath.Join(dir, name))
		if err != nil {
			return err
		}
		_, err = io.Copy(out, f)
		f.Close()
		if err != nil {
			return err
		}
	}
	return nil
}

// dashLocalName 为 MPD URL 生成合理的本地 mp4 文件名。
func dashLocalName(raw string) string {
	return hlsLocalName(raw)
}
