package main

// HLS 下载 + 本地合并引擎。
//
// 流程：
//  1. ResolveHLS: 抓 master → 选最高码率变体 → 抓 media playlist；
//  2. 并发下载所有分片与 AES key 到本地临时目录（复用 HTTP 客户端）；
//  3. 改写 media playlist 的 URI 指向本地文件（分片 + key）；
//  4. ffmpeg -allowed_extensions ALL -i local.m3u8 -c copy dest 合并封装为 mp4；
//  5. 清理临时目录，回投进度。
//
// 用 ffmpeg 而非纯 Go 拼接：分片可能是 AES-128 加密、MPEG-TS 时间戳交错，
// ffmpeg 能正确处理解密、时间戳与封装，避免自己实现带来的音画不同步。

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/robertpanvip/vidpeek/sniffer"
)

const hlsUA = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/124.0 Safari/537.36"

// HLSResult 是解析 HLS 后的结果。
type HLSResult struct {
	MediaURL  string
	MediaText string             // 最终 media playlist 原文（改写 URI 用，保留全部标签）
	Playlist  sniffer.Playlist
}

// mediaTaskMu 保护当前媒体下载任务（HLS/DASH）的取消上下文。
// 修复评审 P1：HLS/DASH 原先游离在 CancelFetch（只操作 activeTask）之外，
// 取消按钮对它们无效。现在 FetchHLS/FetchDASH 通过 beginMediaTask 注册 context，
// CancelFetch 一并取消；取消后不再回投进度，ffmpeg 合并用 CommandContext 联动中断。
var (
	mediaTaskMu sync.Mutex
	mediaCancel context.CancelFunc
)

// beginMediaTask 注册新的媒体下载任务：取消在途旧任务，返回本次的 ctx 与 cancel。
func beginMediaTask() (context.Context, context.CancelFunc) {
	mediaTaskMu.Lock()
	defer mediaTaskMu.Unlock()
	if mediaCancel != nil {
		mediaCancel()
	}
	ctx, cancel := context.WithCancel(context.Background())
	mediaCancel = cancel
	return ctx, cancel
}

// cancelMediaTask 取消当前媒体下载任务（HLS/DASH）。
func cancelMediaTask() {
	mediaTaskMu.Lock()
	defer mediaTaskMu.Unlock()
	if mediaCancel != nil {
		mediaCancel()
	}
}

// maxHLSItems 单次下载的分片+key 总数上限：防御异常/超长播放列表
// 一口气创建海量任务拖垮内存（评审建议的分片规模限制）。var 供测试调小。
var maxHLSItems = 20000

// ResolveHLS 抓 master 选最佳码率，再抓 media。输入已是 media 时直接返回。
func ResolveHLS(m3u8URL string, timeout time.Duration) (HLSResult, error) {
	return ResolveHLSCtx(context.Background(), m3u8URL, timeout)
}

// ResolveHLSCtx 同 ResolveHLS，ctx 取消时中断抓取。
func ResolveHLSCtx(ctx context.Context, m3u8URL string, timeout time.Duration) (HLSResult, error) {
	if timeout <= 0 {
		timeout = 12 * time.Second
	}
	client := &http.Client{Timeout: timeout}
	text, finalURL, err := fetchTextCtx(ctx, client, m3u8URL, sniffer.ScopedHeadersFor(m3u8URL, sniffer.GlobalHeaders()))
	if err != nil {
		return HLSResult{}, err
	}
	pl, err := sniffer.ParseHLS(text, finalURL)
	if err != nil {
		return HLSResult{}, err
	}
	if pl.IsMaster {
		best, ok := pl.BestVariant()
		if !ok {
			return HLSResult{}, fmt.Errorf("master 无可用码率变体: %s", m3u8URL)
		}
		text, finalURL, err = fetchTextCtx(ctx, client, best.URL, sniffer.ScopedHeadersFor(best.URL, sniffer.GlobalHeaders()))
		if err != nil {
			return HLSResult{}, err
		}
		pl, err = sniffer.ParseHLS(text, finalURL)
		if err != nil {
			return HLSResult{}, err
		}
	}
	return HLSResult{MediaURL: finalURL, MediaText: text, Playlist: pl}, nil
}

func fetchText(client *http.Client, rawURL string, headers map[string]string) (string, string, error) {
	return fetchTextCtx(context.Background(), client, rawURL, headers)
}

func fetchTextCtx(ctx context.Context, client *http.Client, rawURL string, headers map[string]string) (string, string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return "", "", fmt.Errorf("构造请求失败: %w", err)
	}
	req.Header.Set("User-Agent", hlsUA)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", "", fmt.Errorf("抓取 %q 失败: %w", rawURL, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", "", fmt.Errorf("%q 返回 HTTP %d", rawURL, resp.StatusCode)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return "", "", err
	}
	return string(b), resp.Request.URL.String(), nil
}

// ffmpegBin 探测 ffmpeg 可执行文件，优先级与 Rust 后端 util.rs::resolve_ffmpeg_bin 一致：
//   1. FFMPEG_PATH 环境变量（显式指定）
//   2. 应用可执行文件同目录（随包携带的裁剪版，零配置）
//   3. PATH
// HLS/DASH 合并这条链路走 Go 侧，必须与 Rust 播放解码用同一个 ffmpeg 定位口径。
func ffmpegBin() (string, error) {
	if p := os.Getenv("FFMPEG_PATH"); p != "" {
		if _, err := os.Stat(p); err == nil {
			return p, nil
		}
	}
	// 应用同目录：Windows 带 .exe，Unix 无后缀。
	if exe, err := os.Executable(); err == nil {
		if p := findFFmpegInDir(filepath.Dir(exe)); p != "" {
			return p, nil
		}
	}
	if p, err := exec.LookPath("ffmpeg"); err == nil {
		return p, nil
	}
	return "", fmt.Errorf("未找到 ffmpeg（设置 FFMPEG_PATH、随包携带或加入 PATH）")
}

// findFFmpegInDir 在指定目录查找 ffmpeg（Windows 优先 .exe），找不到返回空串。
// 纯函数（仅依赖目录参数），便于用临时目录单测「随包携带」场景。
func findFFmpegInDir(dir string) string {
	for _, name := range []string{"ffmpeg.exe", "ffmpeg"} {
		p := filepath.Join(dir, name)
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	return ""
}

// FetchHLS 下载并合并 HLS 到本地文件。cb 回投进度（与 StartFetch 的 FetchProgress 同构）。
func FetchHLS(m3u8URL, dest string, threads int, cb func(FetchProgress)) {
	FetchHLSCtx(context.Background(), m3u8URL, dest, threads, cb)
}

// FetchHLSCtx 同 FetchHLS：ctx 由 beginMediaTask 提供，CancelFetch 取消后
// 抓取/下载/合并全部中断，进度回投停止（canceled 状态只发一次）。
func FetchHLSCtx(ctx context.Context, m3u8URL, dest string, threads int, cb func(FetchProgress)) {
	if threads < 1 {
		threads = 8
	}
	emit := func(p FetchProgress) {
		if cb != nil {
			cb(p)
		}
	}
	emit(FetchProgress{State: "running", Percent: 0, LoadedText: "解析播放列表…"})

	res, err := ResolveHLSCtx(ctx, m3u8URL, 15*time.Second)
	if err != nil {
		emit(progressForCancel(ctx, err))
		return
	}
	pl := res.Playlist
	total := len(pl.Segments)
	if total == 0 {
		emit(FetchProgress{State: "error", ErrMsg: "播放列表无分片"})
		return
	}

	// 临时目录
	tmpDir, err := os.MkdirTemp("", "vidpeek-hls-*")
	if err != nil {
		emit(FetchProgress{State: "error", ErrMsg: err.Error()})
		return
	}
	defer os.RemoveAll(tmpDir)

	// 收集需要下载的唯一 URL：分片 + key。
	type dlItem struct {
		url      string
		localAbs string
	}
	var items []dlItem
	keyMap := map[string]string{} // 原始 key URI → 本地引用
	for _, s := range pl.Segments {
		if s.Key != nil && s.Key.Method == "AES-128" && s.Key.URI != "" {
			if _, ok := keyMap[s.Key.URI]; !ok {
				ref := "key-" + strconv.Itoa(len(keyMap)) + ".bin"
				keyMap[s.Key.URI] = ref
				items = append(items, dlItem{s.Key.URI, filepath.Join(tmpDir, ref)})
			}
		}
	}
	// 分片去重（同一 URI 复用同一本地文件）。
	segMap := map[string]string{}
	for i := range pl.Segments {
		u := pl.Segments[i].URI
		if _, ok := segMap[u]; !ok {
			ext := filepath.Ext(u)
			if ext == "" {
				ext = ".ts"
			}
			ref := "seg-" + strconv.Itoa(len(segMap)) + ext
			segMap[u] = ref
			items = append(items, dlItem{u, filepath.Join(tmpDir, ref)})
		}
	}
	if len(items) > maxHLSItems {
		emit(FetchProgress{State: "error", ErrMsg: fmt.Sprintf("播放列表分片过多（%d > %d），疑似点播列表异常，已中止", len(items), maxHLSItems)})
		return
	}

	// 固定 worker pool：goroutine 数量 = threads，不再每分片一个 goroutine
	// （旧实现 semaphore 只限并发不限 goroutine 总数，数万分片列表会创建数万 goroutine）。
	var done int64
	var firstErr atomic.Value
	client := &http.Client{Timeout: 30 * time.Second}
	jobs := make(chan dlItem)
	var wg sync.WaitGroup
	for w := 0; w < threads; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for it := range jobs {
				if ctx.Err() != nil {
					continue // 取消后清空队列，不再发起新下载
				}
				// 按分片目标域过滤凭据：清单里的第三方 CDN 不带源站 Cookie。
				if err := downloadToFileCtx(ctx, client, it.url, it.localAbs, sniffer.ScopedHeadersFor(it.url, sniffer.GlobalHeaders())); err != nil && ctx.Err() == nil {
					if firstErr.Load() == nil {
						firstErr.Store(err)
					}
					_ = err
				}
				n := atomic.AddInt64(&done, 1)
				pct := float64(n) / float64(len(items)) * 85 // 下载占 85%，合并占 15%
				if ctx.Err() == nil {
					emit(FetchProgress{
						State:      "running",
						Percent:    pct,
						Speed:      "并发下载",
						LoadedText: fmt.Sprintf("分片 %d/%d", n, len(items)),
					})
				}
			}
		}(w)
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

	// 改写原始 playlist 文本：保留全部标签（TARGETDURATION/MEDIA-SEQUENCE 等），
	// 只把分片 URI 行与 #EXT-X-KEY 的 URI 换成本地文件名。
	localM3U8 := filepath.Join(tmpDir, "local.m3u8")
	if err := rewritePlaylist(res.MediaText, res.MediaURL, keyMap, segMap, localM3U8); err != nil {
		emit(FetchProgress{State: "error", ErrMsg: err.Error()})
		return
	}

	// ffmpeg 合并封装（CommandContext：任务取消时联动杀掉 ffmpeg）
	emit(FetchProgress{State: "running", Percent: 88, LoadedText: "正在合并分片…"})
	bin, err := ffmpegBin()
	if err != nil {
		emit(FetchProgress{State: "error", ErrMsg: err.Error()})
		return
	}
	_ = os.Remove(dest) // ffmpeg 不覆盖已存在文件
	cmd := exec.CommandContext(ctx, bin,
		"-allowed_extensions", "ALL",
		"-i", localM3U8,
		"-c", "copy",
		"-bsf:a", "aac_adtstoasc",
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

	emit(FetchProgress{State: "done", Percent: 100, Speed: "", LoadedText: "HLS 已合并为本地 MP4"})
}

// progressForCancel 把解析阶段的中断归为 canceled（用户取消）或 error（真失败）。
func progressForCancel(ctx context.Context, err error) FetchProgress {
	if ctx.Err() != nil {
		return FetchProgress{State: "canceled", ErrMsg: "已取消"}
	}
	return FetchProgress{State: "error", ErrMsg: err.Error()}
}

// keyURICaptRe 捕获 #EXT-X-KEY 里 URI="..." 的值。
var keyURICaptRe = regexp.MustCompile(`(?i)URI\s*=\s*["']([^"']+)["']`)

// absURI 把相对 URI 基于 base 绝对化（sniffer.absolute 的本地等价实现）。
func absURI(base *url.URL, raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if base == nil {
		return raw
	}
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return base.ResolveReference(u).String()
}

// rewritePlaylist 逐行改写 playlist：保留所有标签，仅替换分片 URI 行与 key URI。
// keyMap/segMap 的键是绝对化后的 URI；mediaURL 作为 base 把原文里的相对 URI 绝对化后查表。
func rewritePlaylist(text, mediaURL string, keyMap, segMap map[string]string, dest string) error {
	base, _ := url.Parse(mediaURL)
	lines := strings.Split(text, "\n")
	out := make([]string, 0, len(lines))
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(trimmed, "#EXT-X-KEY:"):
			if m := keyURICaptRe.FindStringSubmatch(trimmed); len(m) == 2 {
				absKey := absURI(base, m[1])
				if ref, ok := keyMap[absKey]; ok {
					// 用本地文件名替换引号里的原 URI，保留 METHOD/IV 等其它属性。
					out = append(out, strings.Replace(trimmed, m[1], ref, 1))
					continue
				}
			}
			out = append(out, line)
		case trimmed == "" || strings.HasPrefix(trimmed, "#"):
			out = append(out, line)
		default:
			absSeg := absURI(base, trimmed)
			if ref, ok := segMap[absSeg]; ok {
				out = append(out, ref)
			} else {
				out = append(out, line)
			}
		}
	}
	return os.WriteFile(dest, []byte(strings.Join(out, "\n")), 0o644)
}

func downloadToFile(client *http.Client, rawURL, dest string, headers map[string]string) error {
	return downloadToFileCtx(context.Background(), client, rawURL, dest, headers)
}

func downloadToFileCtx(ctx context.Context, client *http.Client, rawURL, dest string, headers map[string]string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", hlsUA)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("HTTP %d: %s", resp.StatusCode, rawURL)
	}
	f, err := os.Create(dest)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = io.Copy(f, resp.Body)
	return err
}

// hlsLocalName 为 m3u8 URL 生成合理的本地 mp4 文件名。
func hlsLocalName(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return "video.mp4"
	}
	base := filepath.Base(u.Path)
	base = strings.TrimSuffix(base, filepath.Ext(base))
	if base == "" || base == "." {
		base = "video"
	}
	return base + ".mp4"
}
