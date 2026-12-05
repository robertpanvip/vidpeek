package sniffer

// 内嵌浏览器兜底解析（站点无关）：
// 在 Windows 上用系统自带的 Edge WebView2 Runtime（Win10/11 预装，应用不打包
// Chromium，体积几乎不增），隐藏窗口渲染页面，等 JS 执行完再读 <video> 的
// src/currentSrc 与同源 iframe 内的 video；疑似播放器 iframe 会作为顶层页面
// 再加载一次，以绕过跨域读不到 contentDocument 的限制。
// 非 Windows 平台降级为 nil（走纯 HTTP 解析），保证这里能编译、不引入浏览器依赖。
//
// 平台实现：
//   - browser_windows.go：WebView2（jchv/go-webview2）
//   - browser_other.go：非 Windows stub
// 本文件只放平台无关的公共逻辑，便于跨平台测试。

import (
	"html"
	"net/url"
	"os"
	"sort"
	"strings"
	"sync"
	"time"
)

// browserWait 页面加载后等待 JS 执行/开始播放的时间。
const browserWait = 6 * time.Second

// browserScanResult 是注入脚本从页面读回的一轮结果。
type browserScanResult struct {
	Videos []string `json:"videos"`
	Frames []string `json:"frames"`
}

// browserCollector 线程安全地汇总多轮扫描结果。
// 每次导航（主页面、播放器 iframe）都会触发一次脚本回调。
type browserCollector struct {
	mu     sync.Mutex
	seen   map[string]string // 视频 URL -> 来源标记
	frames map[string]bool   // iframe 原始 URL（去重）
}

func newBrowserCollector() *browserCollector {
	return &browserCollector{
		seen:   map[string]string{},
		frames: map[string]bool{},
	}
}

// absorb 合并一轮扫描：videos 记为候选，frames 供后续顶层导航用。
func (c *browserCollector) absorb(r browserScanResult, source string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, raw := range r.Videos {
		addBrowserCandidate(c.seen, raw, source)
	}
	for _, raw := range r.Frames {
		raw = strings.TrimSpace(raw)
		if raw != "" {
			c.frames[raw] = true
		}
	}
}

// playerFrames 返回疑似播放器 iframe 的绝对 URL（供平台实现作为顶层再加载）。
func (c *browserCollector) playerFrames(pageURL string) []string {
	base, _ := url.Parse(pageURL)
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]string, 0, len(c.frames))
	for raw := range c.frames {
		abs := resolveURL(base, raw)
		if abs != "" && isPlayerFrame(abs) {
			out = append(out, abs)
		}
	}
	sort.Strings(out)
	return out
}

// entries 把收集到的候选转换为对外 Entry 列表。
func (c *browserCollector) entries() []Entry {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]Entry, 0, len(c.seen))
	for raw, src := range c.seen {
		format := formatOf(raw)
		if format == "" {
			format = "mp4"
		}
		out = append(out, Entry{URL: raw, Format: format, Source: src, Label: labelOf(raw)})
	}
	return out
}

// addBrowserCandidate 过滤 blob:/data:/非视频 URL 后写入 seen（调用方持锁）。
func addBrowserCandidate(seen map[string]string, raw, source string) {
	raw = strings.TrimSpace(html.UnescapeString(raw))
	if raw == "" || strings.HasPrefix(raw, "blob:") || strings.HasPrefix(raw, "data:") {
		return
	}
	lower := strings.ToLower(raw)
	if !isVideoLike(raw) && !strings.Contains(lower, "mime_type=video") &&
		!strings.Contains(lower, "m3u8") {
		return
	}
	if _, ok := seen[raw]; !ok {
		seen[raw] = source
	}
}

// isPlayerFrame 判断 iframe 是否像播放器页（值得作为顶层再加载）。
func isPlayerFrame(raw string) bool {
	lower := strings.ToLower(raw)
	for _, k := range []string{"/player/", "player?", "v2player", "m3u8", "play.php", "video"} {
		if strings.Contains(lower, k) {
			return true
		}
	}
	return false
}

// urlParseBase 解析页面 URL 为 *url.URL，供平台实现用。
func urlParseBase(raw string) (*url.URL, error) {
	return url.Parse(raw)
}

// browserEnabled 是否启用内嵌浏览器兜底（默认关闭，避免每次都起渲染进程）。
func browserEnabled(opts Options) bool {
	if os.Getenv("GX_SNIFF_BROWSER") == "1" {
		return true
	}
	return opts.Browser
}
