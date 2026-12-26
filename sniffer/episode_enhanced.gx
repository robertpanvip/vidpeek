package sniffer

import (
	"encoding/json"
	"html"
	"regexp"
	"strconv"
	"strings"
)

// 剧集嗅探增强来源：JSON-LD、og:video、页面内嵌播放列表。
// 每种来源返回 (url, title, forcedIdx) 三元组，forcedIdx<=0 表示需从 title/URL 推断。
type epCandidate struct {
	url       string
	title     string
	forcedIdx int
}

var (
	jsonLDScriptRe = regexp.MustCompile(`(?is)<script[^>]+type\s*=\s*["']application/ld\+json["'][^>]*>(.*?)</script>`)
	ogVideoRe      = regexp.MustCompile(`(?is)<meta[^>]+(?:property|name)\s*=\s*["']og:video(?::url)?["'][^>]*content\s*=\s*["']([^"']+)["']`)
	ogVideoRe2     = regexp.MustCompile(`(?is)<meta[^>]+content\s*=\s*["']([^"']+)["'][^>]*(?:property|name)\s*=\s*["']og:video(?::url)?["']`)
	// 内嵌播放列表对象：{src|url|file|video: "xxx.mp4|m3u8"}.
	inlinePlaylistRe = regexp.MustCompile(`(?i)["']?(?:src|url|file|video|path)["']?\s*:\s*["']([^"']+\.(?:mp4|m3u8|webm|m4v|mov|ogv)(?:\?[^"']*)?)["']`)
)

// extractEnhancedCandidates 从三种增强来源收集剧集候选。
func extractEnhancedCandidates(htmlText string) []epCandidate {
	var out []epCandidate
	out = append(out, candidatesFromJSONLD(htmlText)...)
	out = append(out, candidatesFromOgVideo(htmlText)...)
	out = append(out, candidatesFromInlinePlaylist(htmlText)...)
	return out
}

// candidatesFromJSONLD 解析 application/ld+json，递归收集 episode/hasPart 里的剧集。
func candidatesFromJSONLD(htmlText string) []epCandidate {
	var out []epCandidate
	for _, m := range jsonLDScriptRe.FindAllStringSubmatch(htmlText, -1) {
		var doc any
		if err := json.Unmarshal([]byte(html.UnescapeString(strings.TrimSpace(m[1]))), &doc); err != nil {
			continue
		}
		walkJSONLD(doc, &out, 0)
	}
	return out
}

func walkJSONLD(node any, out *[]epCandidate, depth int) {
	if depth > 6 {
		return
	}
	switch v := node.(type) {
	case []any:
		for _, item := range v {
			walkJSONLD(item, out, depth+1)
		}
	case map[string]any:
		// 只在「剧集容器」的 episode/hasPart 数组里提取，避免误抓无关对象。
		for _, key := range []string{"episode", "hasPart", "episodes"} {
			arr, ok := v[key].([]any)
			if !ok {
				continue
			}
			for _, item := range arr {
				obj, ok := item.(map[string]any)
				if !ok {
					continue
				}
				u := firstString(obj, "url", "contentUrl", "embedUrl")
				if u == "" {
					continue
				}
				title := firstString(obj, "name", "title")
				idx := 0
				if n, ok := obj["episodeNumber"]; ok {
					idx = toInt(n)
				}
				*out = append(*out, epCandidate{url: u, title: title, forcedIdx: idx})
			}
		}
		// 递归进其它嵌套对象（TVSeries 可能包在 @graph 里）。
		for _, key := range []string{"@graph", "itemListElement", "partOfSeries"} {
			if child, ok := v[key]; ok {
				walkJSONLD(child, out, depth+1)
			}
		}
	}
}

func firstString(obj map[string]any, keys ...string) string {
	for _, k := range keys {
		if s, ok := obj[k].(string); ok && strings.TrimSpace(s) != "" {
			return strings.TrimSpace(s)
		}
	}
	return ""
}

func toInt(v any) int {
	switch n := v.(type) {
	case float64:
		return int(n)
	case int:
		return n
	case json.Number:
		i, _ := strconv.Atoi(string(n))
		return i
	case string:
		i, _ := strconv.Atoi(strings.TrimSpace(n))
		return i
	}
	return 0
}

// candidatesFromOgVideo 从 og:video 取单一视频直链，结合 og:title 推断集数。
func candidatesFromOgVideo(htmlText string) []epCandidate {
	raw := ""
	if m := ogVideoRe.FindStringSubmatch(htmlText); len(m) == 2 {
		raw = m[1]
	} else if m := ogVideoRe2.FindStringSubmatch(htmlText); len(m) == 2 {
		raw = m[1]
	}
	raw = strings.TrimSpace(html.UnescapeString(raw))
	if raw == "" || formatOf(raw) == "" {
		return nil
	}
	title := ""
	if m := ogTitleRe.FindStringSubmatch(htmlText); len(m) == 2 {
		title = html.UnescapeString(m[1])
	}
	return []epCandidate{{url: raw, title: title}}
}

// candidatesFromInlinePlaylist 从 {src|url:"xx.m3u8"} 形式的内嵌播放列表提取，
// 集数从 URL 里的序号推断（如 /v/01.m3u8 → 1）。
func candidatesFromInlinePlaylist(htmlText string) []epCandidate {
	var out []epCandidate
	seen := map[string]bool{}
	for _, m := range inlinePlaylistRe.FindAllStringSubmatch(htmlText, -1) {
		raw := strings.TrimSpace(html.UnescapeString(m[1]))
		if raw == "" || seen[raw] {
			continue
		}
		seen[raw] = true
		out = append(out, epCandidate{url: raw, forcedIdx: indexFromURL(raw)})
	}
	return out
}

// indexFromURL 从 URL 路径里推断集数：优先文件名前导序号，其次路径末尾序号。
func indexFromURL(raw string) int {
	path := raw
	if i := strings.IndexAny(path, "?#"); i >= 0 {
		path = path[:i]
	}
	if i := strings.LastIndexByte(path, '/'); i >= 0 {
		if n := leadingNumber(path[i+1:]); n > 0 {
			return n
		}
	}
	// 路径里最后一段纯数字（如 /play/3/xxx.mp4）。
	parts := strings.Split(path, "/")
	for i := len(parts) - 1; i >= 0; i-- {
		if n, err := strconv.Atoi(strings.TrimSpace(parts[i])); err == nil && n > 0 {
			return n
		}
	}
	return 0
}

func leadingNumber(s string) int {
	i := 0
	for i < len(s) && s[i] >= '0' && s[i] <= '9' {
		i++
	}
	if i == 0 {
		return 0
	}
	n, _ := strconv.Atoi(s[:i])
	return n
}
