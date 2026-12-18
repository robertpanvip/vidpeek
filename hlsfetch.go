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

// ResolveHLS 抓 master 选最佳码率，再抓 media。输入已是 media 时直接返回。
func ResolveHLS(m3u8URL string, timeout time.Duration) (HLSResult, error) {
	if timeout <= 0 {
		timeout = 12 * time.Second
	}
	client := &http.Client{Timeout: timeout}
	headers := sniffer.GlobalHeaders()
	text, finalURL, err := fetchText(client, m3u8URL, headers)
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
		text, finalURL, err = fetchText(client, best.URL, headers)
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
	req, err := http.NewRequest(http.MethodGet, rawURL, nil)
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
	if threads < 1 {
		threads = 8
	}
	emit := func(p FetchProgress) {
		if cb != nil {
			cb(p)
		}
	}
	emit(FetchProgress{State: "running", Percent: 0, LoadedText: "解析播放列表…"})

	res, err := ResolveHLS(m3u8URL, 15*time.Second)
	if err != nil {
		emit(FetchProgress{State: "error", ErrMsg: err.Error()})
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

	// 并发下载
	var done int64
	var firstErr atomic.Value
	sema := make(chan struct{}, threads)
	var wg sync.WaitGroup
	client := &http.Client{Timeout: 30 * time.Second}
	headers := sniffer.GlobalHeaders()
	for _, it := range items {
		wg.Add(1)
		go func(it dlItem) {
			defer wg.Done()
			sema <- struct{}{}
			defer func() { <-sema }()
			if err := downloadToFile(client, it.url, it.localAbs, headers); err != nil {
				firstErr.CompareAndSwap(nil, err)
			}
			n := atomic.AddInt64(&done, 1)
			pct := float64(n) / float64(len(items)) * 85 // 下载占 85%，合并占 15%
			emit(FetchProgress{
				State:      "running",
				Percent:    pct,
				Speed:      "并发下载",
				LoadedText: fmt.Sprintf("分片 %d/%d", n, len(items)),
			})
		}(it)
	}
	wg.Wait()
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

	// ffmpeg 合并封装
	emit(FetchProgress{State: "running", Percent: 88, LoadedText: "正在合并分片…"})
	bin, err := ffmpegBin()
	if err != nil {
		emit(FetchProgress{State: "error", ErrMsg: err.Error()})
		return
	}
	_ = os.Remove(dest) // ffmpeg 不覆盖已存在文件
	cmd := exec.Command(bin,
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
		emit(FetchProgress{State: "error", ErrMsg: fmt.Sprintf("ffmpeg 合并失败: %v | %s", err, strings.TrimSpace(ffErr.String()))})
		return
	}
	if st, err := os.Stat(dest); err != nil || st.Size() == 0 {
		emit(FetchProgress{State: "error", ErrMsg: "合并结果为空"})
		return
	}

	emit(FetchProgress{State: "done", Percent: 100, Speed: "", LoadedText: "HLS 已合并为本地 MP4"})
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
	req, err := http.NewRequest(http.MethodGet, rawURL, nil)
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
