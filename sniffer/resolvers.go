package sniffer

// resolvers.go —— 多解析方式后台自动串联（无需用户切换）。
//
// 设计：把每一种「找视频」的方式抽象成一个具名策略，按优先级依次尝试，
// 命中即停（除非策略声明要合并）。全部纯 HTTP 策略都失败后，才走浏览器兜底。
// 这样绝大多数站点（含苹果 CMS 加密播放、JSON-LD/og:video、内嵌播放列表、
// HLS/DASH manifest 直出）都不用启动 WebView2/无头浏览器。
//
// 与 Fetch 的关系：Fetch 保持既有行为不变（供既有测试/调用方稳定使用）；
// FetchWithTrace 是本文件的增强入口，返回每个策略的命中情况供 UI 展示。
// bridge.ParsePage 走 FetchWithTrace。

import (
	"fmt"
	"html"
	"net/url"
	"regexp"
	"strings"
	"time"
)

// ParseStep 记录一个解析策略的执行结果（供 UI 展示命中方式）。
type ParseStep struct {
	Name   string // 策略名：direct / html / structured / maccms / hls-dash / browser
	Hit    int    // 该策略命中的候选数
	Detail string // 简要说明，如 "JSON-LD"、"og:video"
}

// ParseResult 是带追踪的解析结果。
type ParseResult struct {
	Entries  []Entry
	Steps    []ParseStep
	Resolver string // 最终采用的方式（命中策略名），如 "html" / "maccms" / "browser"

	// Body / FinalURL 是本次抓取到的页面 HTML 与跟随跳转后的地址。
	// 供调用方复用同一份页面提取剧集列表、页面剧名，避免为每件事各抓一遍页面
	// （同一 URL 三次往返是「解析等待久」的主因）。直链/浏览器策略下为空。
	Body     []byte
	FinalURL string
}

// resolver 是一个解析策略。needBody=true 表示需要先抓 HTML。
type resolver struct {
	name     string
	detail   string
	needBody bool
	run      func(pageURL string, body []byte, finalURL string, opts Options) ([]Entry, string)
}

// structuredRe —— JSON-LD / og:video / 内嵌播放列表里的视频直链。
var (
	ldContentURLRe = regexp.MustCompile(`(?i)["'](?:contentUrl|embedUrl|url)["']\s*:\s*["']([^"']+\.(?:mp4|m3u8|webm|m4v|mov|ogv|mpd)(?:\?[^"']*)?)["']`)
	ldVideoObjRe   = regexp.MustCompile(`(?is)["']?@type["']?\s*:\s*["']VideoObject["'][^}]{0,800}`)
)

// defaultResolvers 返回按优先级排序的解析策略链。
// 顺序即优先级：直链 > 结构化数据(JSON-LD/og:video/播放列表) > HTML 标签/内联
// > 苹果CMS加密 > HLS/DASH > 浏览器。精确策略在前、宽泛正则兜底。
func defaultResolvers() []resolver {
	return []resolver{
		{
			name: "direct", detail: "视频直链",
			run: func(pageURL string, body []byte, finalURL string, opts Options) ([]Entry, string) {
				if e, ok := ExtractDirect(pageURL); ok {
					return []Entry{e}, "直链"
				}
				return nil, ""
			},
		},
		{
			// 精确策略优先：structured 明确知道 URL 来自 VideoObject/og:video/播放列表，
			// 命中来源更准确；html 的正则很宽泛，放后面兜底。
			name: "structured", detail: "JSON-LD/og:video/播放列表",
			needBody: true,
			run: func(pageURL string, body []byte, finalURL string, opts Options) ([]Entry, string) {
				return extractStructured(string(body), finalURL)
			},
		},
		{
			name: "html", detail: "页面标签/内联链接",
			needBody: true,
			run: func(pageURL string, body []byte, finalURL string, opts Options) ([]Entry, string) {
				return Extract(string(body), finalURL), "标签/内联"
			},
		},
		{
			name: "maccms", detail: "苹果CMS/加密播放",
			needBody: true,
			run: func(pageURL string, body []byte, finalURL string, opts Options) ([]Entry, string) {
				return ResolveMaccms(finalURL, body, opts), "AES 解密"
			},
		},
		{
			name: "hls-dash", detail: "HLS/DASH 清单",
			needBody: true,
			run: func(pageURL string, body []byte, finalURL string, opts Options) ([]Entry, string) {
				return extractManifest(string(body), finalURL)
			},
		},
		{
			name: "browser", detail: "浏览器渲染兜底",
			run: func(pageURL string, body []byte, finalURL string, opts Options) ([]Entry, string) {
				if !browserEnabled(opts) {
					return nil, ""
				}
				// 浏览器渲染需要等 JS 执行（browserWait≈6s），给足超时。
				bopts := opts
				if bopts.Timeout < 40*time.Second {
					bopts.Timeout = 40 * time.Second
				}
				return browserSniff(finalURL, bopts), "WebView2/CDP"
			},
		},
	}
}

// episodePlayLinkRe 匹配苹果CMS 剧集列表里的播放页链接（如 play/2/1.html）。
var episodePlayLinkRe = regexp.MustCompile(`(?i)href=["']([^"']*?play/\d+/\d+\.html)["']`)

// firstEpisodePage 把「详情页/剧集列表页」跟进到第一集播放页。
// 这类页面本身没有 player_aaaa/<video>，视频地址藏在播放页里；不跟进时
// 所有纯 HTTP 策略都会落空，最终误触发 WebView2 兜底（还会弹出浏览器窗口）。
// 已是播放页或无剧集链接时安全返回 false，不改变既有行为。
func firstEpisodePage(body []byte, finalURL string, opts Options) ([]byte, string, bool) {
	s := string(body)
	if strings.Contains(s, "player_aaaa") || strings.Contains(s, "<video") {
		return nil, "", false
	}
	if base, err := url.Parse(finalURL); err == nil && strings.Contains(base.Path, "/play/") {
		return nil, "", false
	}
	m := episodePlayLinkRe.FindStringSubmatch(s)
	if len(m) < 2 {
		return nil, "", false
	}
	base, err := url.Parse(finalURL)
	if err != nil {
		return nil, "", false
	}
	epURL := absolute(base, m[1])
	if epURL == "" || epURL == finalURL {
		return nil, "", false
	}
	b, fu, err := fetchHTML(epURL, opts)
	if err != nil {
		return nil, "", false
	}
	return b, fu, true
}

// FetchWithTrace 多策略串联解析，返回带命中追踪的结果。
// 任何策略命中（len>0）即停止后续策略；浏览器策略仅在纯 HTTP 全部失败后执行。
func FetchWithTrace(pageURL string, opts Options) (ParseResult, error) {
	return fetchWithResolvers(pageURL, opts, defaultResolvers())
}

// fetchWithResolvers 是 FetchWithTrace 的可注入内核：resolvers 由调用方指定，
// 便于测试用 mock 浏览器策略验证「HTTP 抓取失败仍降级到浏览器兜底」。
func fetchWithResolvers(pageURL string, opts Options, resolvers []resolver) (ParseResult, error) {
	pageURL = strings.TrimSpace(pageURL)
	if pageURL == "" {
		return ParseResult{}, fmt.Errorf("sniffer: 页面 URL 为空")
	}
	if _, err := url.Parse(pageURL); err != nil {
		return ParseResult{}, fmt.Errorf("sniffer: 非法 URL %q: %w", pageURL, err)
	}

	res := ParseResult{}
	stage := func(s string) {
		if opts.OnStage != nil {
			opts.OnStage(s)
		}
	}
	stage("识别链接")
	var body []byte
	finalURL := pageURL
	bodyFetched := false
	bodyFailed := false
	var fetchErr error // HTML 抓取失败原因：不立即返回，留给链尾浏览器兜底

	for _, r := range resolvers {
		step := ParseStep{Name: r.name, Detail: r.detail}

		// 需要 HTML 的策略：只抓一次，复用给后续策略。
		if r.needBody && !bodyFetched {
			if bodyFailed {
				// HTML 抓取已失败，跳过所有依赖 HTML 的策略，把机会留给浏览器兜底。
				continue
			}
			stage("抓取页面")
			b, fu, err := fetchHTML(pageURL, opts)
			if err != nil {
				// 关键修复：HTTP 抓取失败（403/超时/TLS/代理）不代表无解——
				// 浏览器兜底用真实内核 + 系统登录态往往仍能拿到页面。旧实现在这里
				// 直接 return err，导致链尾的 browser 策略永远跑不到（Windows 上
				// 系统 WebView2 兜底因此形同虚设），这是「解析失败」的主因。
				// 记录错误并继续，让 needBody=false 的浏览器策略执行。
				bodyFailed = true
				fetchErr = err
				step.Detail = "HTTP 抓取失败，转浏览器兜底"
				res.Steps = append(res.Steps, step)
				continue
			}
			body, finalURL, bodyFetched = b, fu, true
			stage("分析页面")
			// 苹果CMS 详情页（剧集列表页）本身没有播放器，视频地址藏在
			// 第一集的播放页里。若本页无播放器但有 /play/s/n.html 剧集链接，
			// 自动跟进第一集，后续策略（尤其 maccms）就能拿到 player_aaaa。
			if pb, pu, ok := firstEpisodePage(body, finalURL, opts); ok {
				body, finalURL = pb, pu
			}
			// 回传页面内容，供调用方复用（剧集/剧名从同一份 HTML 提取）。
			// 这里保留详情页原文与地址：桥接层按它算剧集链接的相对基准；
			// 内部的 body/finalURL 已跟进到第一集播放页，仅供解析策略使用。
			res.Body, res.FinalURL = b, fu
		}
		// 浏览器策略用原始 pageURL 还是 finalURL？用 finalURL（跟随跳转后的地址）。
		target := pageURL
		if r.needBody {
			target = finalURL
		}

		entries, detail := r.run(target, body, finalURL, opts)
		if r.name == "browser" {
			// 浏览器兜底是整条链里最慢的一步（等 JS ≈6s 起），单独亮出来
			// 让用户知道没卡死、在换更重的手段。
			stage("浏览器渲染")
		}
		if detail != "" {
			step.Detail = detail
		}
		step.Hit = len(entries)
		res.Steps = append(res.Steps, step)

		if len(entries) > 0 {
			res.Entries = dedupEntries(entries)
			res.Resolver = r.name
			return res, nil
		}
	}
	// 兜底也没命中：若 HTML 曾抓取失败，返回原始错误（保留「解析失败」语义与文案）；
	// 否则返回 nil（未发现视频源，由调用方给出更友好的引导文案）。
	if fetchErr != nil {
		return res, fetchErr
	}
	return res, nil
}

// extractStructured 从 JSON-LD VideoObject / og:video / 内嵌播放列表提取视频直链。
// 这是纯 HTTP 解析的重要补充：很多站点 HTML 里没有 <video> 标签，但有结构化元数据。
func extractStructured(htmlText, baseURL string) ([]Entry, string) {
	base, _ := url.Parse(baseURL)
	seen := map[string]*Entry{}
	detail := ""

	add := func(raw, source string) {
		raw = strings.TrimSpace(html.UnescapeString(raw))
		if raw == "" {
			return
		}
		abs := absolute(base, raw)
		if abs == "" || formatOf(abs) == "" {
			return
		}
		if _, dup := seen[abs]; dup {
			return
		}
		seen[abs] = &Entry{URL: abs, Format: formatOf(abs), Source: source, Label: labelOf(abs)}
	}

	// 1) JSON-LD VideoObject 的 contentUrl/embedUrl。
	for _, m := range ldVideoObjRe.FindAllString(htmlText, -1) {
		for _, u := range ldContentURLRe.FindAllStringSubmatch(m, -1) {
			add(u[1], "structured")
		}
	}
	// 2) og:video。
	for _, raw := range ogVideoURLs(htmlText) {
		add(raw, "structured")
	}
	// 3) 内嵌播放列表 {src|url:"xx.m3u8"}（复用剧集增强里的正则）。
	for _, m := range inlinePlaylistRe.FindAllStringSubmatch(htmlText, -1) {
		add(m[1], "structured")
	}

	if len(seen) > 0 {
		detail = "JSON-LD/og:video/播放列表"
	}
	out := make([]Entry, 0, len(seen))
	for _, e := range seen {
		out = append(out, *e)
	}
	return out, detail
}

// ogVideoURLs 兼容属性顺序颠倒的 og:video meta 标签。
func ogVideoURLs(htmlText string) []string {
	var out []string
	for _, m := range ogVideoRe.FindAllStringSubmatch(htmlText, -1) {
		out = append(out, m[1])
	}
	for _, m := range ogVideoRe2.FindAllStringSubmatch(htmlText, -1) {
		out = append(out, m[1])
	}
	return out
}

// extractManifest 从 HTML 里找 HLS/DASH manifest 直链（m3u8/mpd 已在 Extract 覆盖，
// 这里补 JSON/JS 变量里带转义的 manifest，以及 .mpd 特例）。
func extractManifest(htmlText, baseURL string) ([]Entry, string) {
	base, _ := url.Parse(baseURL)
	seen := map[string]*Entry{}
	// 匹配转义或未转义的 manifest URL。
	re := regexp.MustCompile(`(?i)(?:https?:)?//[^\s"'<>\\]+\.(?:m3u8|mpd)(?:\?[^\s"'<>\\]*)?`)
	for _, m := range re.FindAllString(htmlText, -1) {
		raw := strings.TrimSpace(html.UnescapeString(m))
		abs := absolute(base, raw)
		if abs == "" || formatOf(abs) == "" {
			continue
		}
		if _, dup := seen[abs]; dup {
			continue
		}
		seen[abs] = &Entry{URL: abs, Format: formatOf(abs), Source: "manifest", Label: labelOf(abs)}
	}
	out := make([]Entry, 0, len(seen))
	for _, e := range seen {
		out = append(out, *e)
	}
	detail := ""
	if len(out) > 0 {
		detail = "HLS/DASH 清单"
	}
	return out, detail
}

// dedupEntries 按 URL 去重，保留首次出现的来源。
func dedupEntries(in []Entry) []Entry {
	seen := map[string]bool{}
	out := make([]Entry, 0, len(in))
	for _, e := range in {
		if e.URL == "" || seen[e.URL] {
			continue
		}
		seen[e.URL] = true
		out = append(out, e)
	}
	return out
}

// ResolverLabel 把策略名翻译成中文展示名，供 UI 状态栏使用。
func ResolverLabel(name string) string {
	switch name {
	case "direct":
		return "直链"
	case "html":
		return "页面标签"
	case "structured":
		return "结构化数据"
	case "maccms":
		return "苹果CMS加密"
	case "hls-dash":
		return "HLS/DASH清单"
	case "browser":
		return "浏览器渲染"
	default:
		return name
	}
}
