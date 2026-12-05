package sniffer

import (
	"html"
	"regexp"
	"strings"
)

// FetchTitle 抓取 pageURL 并提取页面剧名（复用 Fetch 的抓取选项与 UA）。
func FetchTitle(pageURL string, opts Options) (string, error) {
	body, _, err := fetchHTML(pageURL, opts)
	if err != nil {
		return "", err
	}
	return ExtractPageTitle(string(body)), nil
}

var (
	titleTagRe = regexp.MustCompile(`(?is)<title[^>]*>\s*(.*?)\s*</title>`)
	// og:title / twitter:title，兼容 content 在前或在后。
	ogTitleRe = regexp.MustCompile(`(?is)<meta[^>]+(?:property|name)\s*=\s*["'](?:og:title|twitter:title)["'][^>]*content\s*=\s*["']([^"']+)["']`)
	ogTitleRe2 = regexp.MustCompile(`(?is)<meta[^>]+content\s*=\s*["']([^"']+)["'][^>]*(?:property|name)\s*=\s*["'](?:og:title|twitter:title)["']`)
	// 结尾的集数表达：第3集 / 50集 / EP 12 / 第12话 等。
	epSuffixRe = regexp.MustCompile(`(?i)(?:[\s\-—_|]+(?:第\s*)?\d+\s*(?:集|话|期)|[\s\-—_|]+ep(?:isode)?\s*\.?\s*\d+)$`)
	// 纯集数段（用于分段时跳过，如「第3集 | 牧神记」里的第一段）。
	pureEpRe = regexp.MustCompile(`(?i)^(?:第\s*)?\d+\s*(?:集|话|期)?$|^(?:ep|episode)\s*\.?\s*\d+$`)
	// 站点通用词段（分段时跳过，如「在线观看」「Omofun动漫」）。
	siteWordRe = regexp.MustCompile(`(?i)在线观看|在线播放|影院|播放器|观看|动漫|电影网|影视|^site$|^home$`)
	// 站点分隔符：竖线优先，其次连字符/下划线。
	pipeSepRe = regexp.MustCompile(`[|｜]`)
	dashSepRe = regexp.MustCompile(`[\-—_]`)
)

// ExtractPageTitle 从 HTML 提取页面标题并清洗为纯剧名：
// 去掉集数后缀（「牧神记 50集」→「牧神记」）与站点后缀（「-Omofun动漫」「| Site」），
// 优先取 <title>，其次 og:title / twitter:title。取不到返回空串。
func ExtractPageTitle(htmlText string) string {
	raw := ""
	if m := titleTagRe.FindStringSubmatch(htmlText); len(m) == 2 {
		raw = m[1]
	} else if m := ogTitleRe.FindStringSubmatch(htmlText); len(m) == 2 {
		raw = m[1]
	} else if m := ogTitleRe2.FindStringSubmatch(htmlText); len(m) == 2 {
		raw = m[1]
	}
	raw = html.UnescapeString(strings.TrimSpace(raw))
	if raw == "" {
		return ""
	}
	return cleanTitle(raw)
}

// cleanTitle 分段并挑出最像剧名的一段，再去掉集数后缀。
func cleanTitle(raw string) string {
	var candidates []string
	if pipeSepRe.MatchString(raw) {
		candidates = pipeSepRe.Split(raw, -1)
	} else if dashSepRe.MatchString(raw) {
		// 站点后缀通常在最后一个连字符之后，只在最后一段处切开，
		// 避免误伤剧名自身含连字符的情况（如「蜘蛛侠-平行宇宙」）。
		idx := strings.LastIndexAny(raw, "-—_")
		if idx > 0 {
			candidates = []string{raw[:idx], raw[idx+1:]}
		}
	}
	if len(candidates) == 0 {
		return stripEpisodeSuffix(raw)
	}
	for _, seg := range candidates {
		seg = strings.TrimSpace(seg)
		if seg == "" || pureEpRe.MatchString(seg) || siteWordRe.MatchString(seg) {
			continue
		}
		return stripEpisodeSuffix(seg)
	}
	return stripEpisodeSuffix(raw)
}

func stripEpisodeSuffix(s string) string {
	s = strings.TrimSpace(s)
	for {
		next := strings.TrimSpace(epSuffixRe.ReplaceAllString(s, ""))
		if next == s {
			return s
		}
		s = next
	}
}
