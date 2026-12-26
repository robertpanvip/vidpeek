// Package sniffer 从网页 URL 抓取 HTML，提取其中的视频地址（<video>/<source>、
// JSON/JS 内嵌的 .mp4/.m3u8/.webm 直链等），并把相对链接解析为绝对链接。
//
// 这是纯 Go 包，不依赖任何 UI 后端：桌面端（Rust/winit 后端）由宿主 Go 侧
// net/http 直接抓取，不存在浏览器 CORS 限制——正是本项目「网页里卡，本地
// 多线程下载后流畅播放」的出发点。
package sniffer

import (
	"fmt"
	"html"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Entry 是一条解析出的视频候选。
type Entry struct {
	URL    string `json:"url"`    // 绝对地址（已把相对链接基于页面 URL 解析）
	Format string `json:"format"` // mp4 / m3u8 / webm / mov / m4v / other
	Source string `json:"source"` // 提取来源：video / source / link / inline / manifest
	Label  string `json:"label"`  // 简短展示名（文件名或域名）
}

// Option 抓取选项。
type Options struct {
	Timeout   time.Duration      // 单次请求超时，<=0 用 12s
	MaxBytes  int64              // 最多读取的 HTML 字节数，<=0 用 8MiB
	UserAgent string             // 自定义 UA，空用默认浏览器 UA
	Header    map[string]string  // 附加请求头
	Client    *http.Client       // 自定义 client，nil 用默认
	Browser   bool               // 是否启用内嵌浏览器兜底（Windows 用系统 WebView2，其它平台降级为无）
	OnStage   func(stage string) // 解析阶段回调（可选）：抓取页面/分析页面/浏览器渲染，供 UI 显示分段进度
}

// 视频文件扩展名 → 规范格式名。
var extFormat = map[string]string{
	"mp4": "mp4", "m4v": "m4v", "webm": "webm", "mkv": "mkv",
	"mov": "mov", "ogv": "ogv", "mp3": "mp3", "m4a": "m4a",
}

var (
	// 标签属性里的 src/href/data-src，匹配引号或单引号包裹的值。
	attrRe = regexp.MustCompile(`(?i)\b(?:src|href|data-src|data-url|data-video|poster)\s*=\s*["']([^"']+)["']`)
	// 文本/JS/JSON 里出现的完整 URL。
	urlRe = regexp.MustCompile(`(?i)https?://[^\s"'<>\\]+`)
	// 协议相对 URL。
	protoRelRe = regexp.MustCompile(`(?i)//[^\s"'<>\\]+\.(?:mp4|m3u8|webm|m4v|mov|ogv)(?:\?[^\s"'<>\\]*)?`)
	// 裸文件名直链（用于同目录下相对引用）。
	bareRe = regexp.MustCompile(`(?i)[\w./%-]+\.(?:mp4|m3u8|webm|m4v|mov|ogv)(?:\?[^\s"'<>]*)?`)
)

const defaultUA = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/124.0 Safari/537.36"

// Fetch 抓取 pageURL 并解析出视频候选，按「标签 > 内联直链 > 清单」优先级去重排序。
func Fetch(pageURL string, opts Options) ([]Entry, error) {
	if strings.TrimSpace(pageURL) == "" {
		return nil, fmt.Errorf("sniffer: 页面 URL 为空")
	}
	if _, err := url.Parse(pageURL); err != nil {
		return nil, fmt.Errorf("sniffer: 非法 URL %q: %w", pageURL, err)
	}
	body, finalURL, err := fetchHTML(pageURL, opts)
	if err != nil {
		return nil, err
	}
	entries := Extract(string(body), finalURL)
	if len(entries) == 0 {
		// 兜底 1：苹果 CMS + 加密播放链路（站点特定，快）。
		if enc := ResolveMaccms(finalURL, body, opts); len(enc) > 0 {
			entries = append(entries, enc...)
		}
	}
	if len(entries) == 0 && browserEnabled(opts) {
		// 兜底 2：内嵌浏览器真正执行页面 JS 后读 <video>.src（站点无关，较慢）。
		// Windows 用系统自带 WebView2；其它平台返回 nil 安全降级。
		if b := browserSniff(finalURL, opts); len(b) > 0 {
			entries = append(entries, b...)
		}
	}
	return entries, nil
}

// Extract 从 HTML 文本里提取视频候选；baseURL 用于把相对链接绝对化。
func Extract(htmlText, baseURL string) []Entry {
	base, err := url.Parse(baseURL)
	if err != nil {
		base = &url.URL{}
	}
	seen := map[string]*Entry{}
	add := func(raw, source string) {
		raw = strings.TrimSpace(html.UnescapeString(raw))
		if raw == "" {
			return
		}
		abs := absolute(base, raw)
		if abs == "" {
			return
		}
		format := formatOf(abs)
		if format == "" {
			return
		}
		if _, dup := seen[abs]; dup {
			// 同一 URL 被多处引用时，保留更高优先级来源。
			if rank(source) < rank(seen[abs].Source) {
				seen[abs].Source = source
			}
			return
		}
		seen[abs] = &Entry{URL: abs, Format: format, Source: source, Label: labelOf(abs)}
	}

	// 1) 标签属性（<video>/<source>/<a> 等），最高优先级。
	for _, m := range attrRe.FindAllStringSubmatch(htmlText, -1) {
		add(m[1], "video")
	}
	// 2) 完整 URL（覆盖 JS/JSON 内嵌的 mp4/m3u8 直链）。
	for _, m := range urlRe.FindAllString(htmlText, -1) {
		if isVideoLike(m) {
			add(m, "inline")
		}
	}
	// 3) 协议相对 URL。
	for _, m := range protoRelRe.FindAllString(htmlText, -1) {
		add(m, "inline")
	}
	// 4) 裸露的文件名（相对当前页面）。
	for _, m := range bareRe.FindAllString(htmlText, -1) {
		add(m, "link")
	}

	out := make([]Entry, 0, len(seen))
	for _, e := range seen {
		out = append(out, *e)
	}
	sort.SliceStable(out, func(i, j int) bool {
		ri, rj := rank(out[i].Source), rank(out[j].Source)
		if ri != rj {
			return ri < rj
		}
		return out[i].URL < out[j].URL
	})
	return out
}

// ExtractDirect 判断输入本身是否是视频直链（mp4/m3u8 等），是则返回单条候选。
func ExtractDirect(raw string) (Entry, bool) {
	raw = strings.TrimSpace(raw)
	format := formatOf(raw)
	if format == "" {
		return Entry{}, false
	}
	if _, err := url.Parse(raw); err != nil {
		return Entry{}, false
	}
	return Entry{URL: raw, Format: format, Source: "direct", Label: labelOf(raw)}, true
}

func fetchHTML(pageURL string, opts Options) ([]byte, string, error) {
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = 12 * time.Second
	}
	maxBytes := opts.MaxBytes
	if maxBytes <= 0 {
		maxBytes = 8 << 20
	}
	ua := opts.UserAgent
	if ua == "" {
		ua = defaultUA
	}
	client := opts.Client
	if client == nil {
		client = &http.Client{Timeout: timeout}
	}
	req, err := http.NewRequest(http.MethodGet, pageURL, nil)
	if err != nil {
		return nil, "", fmt.Errorf("sniffer: 构造请求失败: %w", err)
	}
	req.Header.Set("User-Agent", ua)
	req.Header.Set("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8")
	for k, v := range ScopedHeadersFor(pageURL, opts.Header) {
		req.Header.Set(k, v)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, "", fmt.Errorf("sniffer: 抓取 %q 失败: %w", pageURL, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, "", fmt.Errorf("sniffer: %q 返回 HTTP %d", pageURL, resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes))
	if err != nil {
		return nil, "", fmt.Errorf("sniffer: 读取 %q 失败: %w", pageURL, err)
	}
	return body, resp.Request.URL.String(), nil
}

func absolute(base *url.URL, raw string) string {
	if strings.HasPrefix(raw, "//") {
		if base.Scheme == "" {
			return ""
		}
		return base.Scheme + ":" + raw
	}
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	if u.Scheme != "" {
		if u.Scheme != "http" && u.Scheme != "https" {
			return ""
		}
		return u.String()
	}
	if base == nil || base.Scheme == "" {
		return ""
	}
	return base.ResolveReference(u).String()
}

func formatOf(raw string) string {
	lower := strings.ToLower(raw)
	// CDN 直链常无文件扩展名，靠 mime_type 参数标识（如 akamaized.net）。
	if strings.Contains(lower, "mime_type=video_mp4") || strings.Contains(lower, "mime_type=video%2fmp4") {
		return "mp4"
	}
	if strings.Contains(lower, "mime_type=application/x-mpegurl") || strings.Contains(lower, "m3u8") {
		return "m3u8"
	}
	// 去掉查询串与锚点后取扩展名。
	path := lower
	if i := strings.IndexAny(path, "?#"); i >= 0 {
		path = path[:i]
	}
	dot := strings.LastIndex(path, ".")
	if dot < 0 {
		return ""
	}
	ext := path[dot+1:]
	if f, ok := extFormat[ext]; ok {
		return f
	}
	if ext == "m3u8" || strings.HasSuffix(path, ".m3u8") {
		return "m3u8"
	}
	if ext == "mpd" || strings.HasSuffix(path, ".mpd") {
		return "mpd"
	}
	return ""
}

func isVideoLike(raw string) bool { return formatOf(raw) != "" }

func rank(source string) int {
	switch source {
	case "video", "direct":
		return 0
	case "inline":
		return 1
	case "link":
		return 2
	default:
		return 3
	}
}

func labelOf(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return raw
	}
	seg := strings.TrimSuffix(u.Path, "/")
	if i := strings.LastIndex(seg, "/"); i >= 0 {
		seg = seg[i+1:]
	}
	if seg == "" {
		return u.Host
	}
	if unescaped, err := url.PathUnescape(seg); err == nil {
		seg = unescaped
	}
	if len(seg) > 48 {
		seg = seg[:48] + "…"
	}
	return seg
}

// HumanBytes 供 UI 展示速度/进度（与下载引擎同款口径）。
func HumanBytes(n float64) string {
	if n <= 0 {
		return "0 B/s"
	}
	units := []string{"B/s", "KB/s", "MB/s", "GB/s"}
	i := 0
	for n >= 1024 && i < len(units)-1 {
		n /= 1024
		i++
	}
	return strconv.FormatFloat(n, 'f', 1, 64) + " " + units[i]
}
