package sniffer

// 剧集列表解析：从视频站页面里提取「第N集 / EP N / 第N话」这类带集数的链接，
// 供播放器做「上一集 / 下一集」导航。纯 Go 实现，不依赖 UI 后端。
//
// 支持两类来源：
//  1. HTML <a href="...">第N集</a>（锚文本带集数，最可靠）；
//  2. JS/JSON 里的 {title:"第N集", url:"/play/3.html"} 对象。
//
// 链接本身是视频直链（mp4/m3u8）时 IsDirect=true，可直接播放；否则是剧集页，
// 需要再抓取该页 Extract 出真正的视频源。

import (
	"html"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// Episode 是一集剧集。
type Episode struct {
	Title    string `json:"title"`     // 展示名，如「第3集」或页面给的标题
	URL      string `json:"url"`       // 绝对化的目标链接
	Index    int    `json:"index"`     // 解析出的集数（用于排序与上下集；无法解析时为 0）
	IsDirect bool   `json:"is_direct"` // URL 本身是否视频直链
	Format   string `json:"format"`    // 直链格式：mp4/m3u8/...；剧集页为空
}

var (
	// <a href=...>文字</a>，非贪婪、不跨标签。
	anchorRe = regexp.MustCompile(`(?is)<a\b[^>]*\bhref\s*=\s*["']([^"']+)["'][^>]*>(.*?)</a>`)
	// JS/JSON 对象：键名可能是 title/name/text 与 url/href/link/src。
	jsonEpRe = regexp.MustCompile(`(?is)["']?(?:title|name|text|label)["']?\s*:\s*["']([^"']{1,80})["'][^}]{0,200}?["']?(?:url|href|link|src)["']?\s*:\s*["']([^"']+)["']`)
	// 锚文本里的集数：第1集 / 第 01 话 / EP2 / E03 / 第12回 / 1集。
	numCNRe = regexp.MustCompile(`(?i)(?:第\s*)?([0-9]{1,4}|[一二三四五六七八九十百零〇两]+)\s*(?:集|话|回|期)`)
	codeRe  = regexp.MustCompile(`(?i)\b(?:ep|e|episode)\s*#?\s*([0-9]{1,4})\b`)
	// 去 HTML 标签。
	tagRe = regexp.MustCompile(`<[^>]+>`)
)

// ExtractEpisodes 从 HTML 文本提取剧集列表；baseURL 用于相对链接绝对化。
// 返回按集数升序、URL 去重的列表。没有任何带集数的链接时返回空切片。
func ExtractEpisodes(htmlText, baseURL string) []Episode {
	base, err := url.Parse(baseURL)
	if err != nil {
		base = &url.URL{}
	}
	seen := map[string]Episode{}

	// addCandidate 支持增强来源显式指定集数（forcedIdx>0），否则从标题/URL 推断。
	addCandidate := func(rawURL, title string, forcedIdx int) {
		rawURL = strings.TrimSpace(html.UnescapeString(rawURL))
		title = strings.TrimSpace(html.UnescapeString(tagRe.ReplaceAllString(title, "")))
		idx := forcedIdx
		if idx <= 0 {
			if n, ok := episodeNumber(title); ok {
				idx = n
			} else {
				idx = indexFromURL(rawURL)
			}
		}
		if idx <= 0 {
			return
		}
		abs := absolute(base, rawURL)
		if abs == "" {
			return
		}
		fmtName := formatOf(abs)
		isDirect := fmtName != ""
		name := title
		if name == "" {
			name = "第" + strconv.Itoa(idx) + "集"
		}
		if old, dup := seen[abs]; dup {
			// 直链优先于剧集页；标题更具体者优先。
			if !old.IsDirect && isDirect {
				old.IsDirect, old.Format = isDirect, fmtName
			}
			if len(name) > len(old.Title) {
				old.Title = name
			}
			seen[abs] = old
			return
		}
		seen[abs] = Episode{Title: name, URL: abs, Index: idx, IsDirect: isDirect, Format: fmtName}
	}
	add := func(rawURL, title string) {
		addCandidate(rawURL, title, 0)
	}

	// 1) <a> 锚文本带集数。
	for _, m := range anchorRe.FindAllStringSubmatch(htmlText, -1) {
		add(m[1], m[2])
	}
	// 2) JS/JSON: {title:"第N集",url:"..."}
	for _, m := range jsonEpRe.FindAllStringSubmatch(htmlText, -1) {
		add(m[2], m[1])
	}
	// 3) 增强来源：JSON-LD / og:video / 内嵌播放列表（与上面结果按 URL 去重）。
	for _, c := range extractEnhancedCandidates(htmlText) {
		addCandidate(c.url, c.title, c.forcedIdx)
	}

	out := make([]Episode, 0, len(seen))
	for _, e := range seen {
		out = append(out, e)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Index != out[j].Index {
			return out[i].Index < out[j].Index
		}
		return out[i].URL < out[j].URL
	})
	return out
}

// episodeNumber 从标题文字里解析集数。中文数字与阿拉伯数字都支持。
func episodeNumber(title string) (int, bool) {
	if m := numCNRe.FindStringSubmatch(title); len(m) == 2 {
		if n, err := strconv.Atoi(m[1]); err == nil {
			return n, true
		}
		if n, ok := cnToInt(m[1]); ok {
			return n, true
		}
	}
	if m := codeRe.FindStringSubmatch(title); len(m) == 2 {
		if n, err := strconv.Atoi(m[1]); err == nil {
			return n, true
		}
	}
	return 0, false
}

// cnToInt 把「十二 / 二十一 / 一百零八」这类中文数字转成 int。
func cnToInt(s string) (int, bool) {
	digit := map[rune]int{
		'零': 0, '〇': 0, '一': 1, '二': 2, '两': 2, '三': 3, '四': 4,
		'五': 5, '六': 6, '七': 7, '八': 8, '九': 9,
	}
	unit := map[rune]int{'十': 10, '百': 100}
	total, section, number := 0, 0, 0
	for _, r := range s {
		if d, ok := digit[r]; ok {
			number = d
			continue
		}
		if u, ok := unit[r]; ok {
			if number == 0 {
				number = 1
			}
			section += number * u
			number = 0
			continue
		}
		return 0, false
	}
	total = section + number
	if total <= 0 {
		return 0, false
	}
	return total, true
}

// FetchEpisodes 抓取 pageURL 并提取剧集列表。
func FetchEpisodes(pageURL string, opts Options) ([]Episode, error) {
	body, finalURL, err := fetchHTML(pageURL, opts)
	if err != nil {
		return nil, err
	}
	return ExtractEpisodes(string(body), finalURL), nil
}
