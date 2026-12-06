package sniffer

import (
	"encoding/xml"
	"fmt"
	"net/url"
	"regexp"
	"strconv"
	"strings"
)

// DASH/MPD 解析：从 MPD XML 提取一条最高码率的 Representation 的分片直链。
// 支持最常见的两种分片描述：
//   - SegmentTemplate（media="seg-$Number$.m4s" + initialization）；
//   - SegmentList（<SegmentURL media="..."> + <Initialization sourceURL="...">）。
// 输出的分片交给上层并发下载 + ffmpeg 合并（与 HLS 链路同构）。

// DASHResult 是一条 DASH 轨道的解析结果。
type DASHResult struct {
	InitURL  string   // 初始化片段（init segment）绝对 URL，为空表示无
	Segments []string // 媒体分片绝对 URL（按播放顺序）
	Duration float64  // 总时长秒（0 表示未知）
	Bandwidth int64   // 选中的码率
}

type mpdDoc struct {
	XMLName     xml.Name `xml:"MPD"`
	Duration    string   `xml:"mediaPresentationDuration,attr"`
	Periods     []mpdPeriod `xml:"Period"`
}
type mpdPeriod struct {
	AdaptationSets []mpdAdaptation `xml:"AdaptationSet"`
}
type mpdAdaptation struct {
	MimeType        string          `xml:"mimeType,attr"`
	Representations []mpdRepresentation `xml:"Representation"`
}
type mpdRepresentation struct {
	ID          string            `xml:"id,attr"`
	Bandwidth   int64             `xml:"bandwidth,attr"`
	BaseURL     string            `xml:"BaseURL"`
	SegmentTpl  *mpdSegmentTemplate `xml:"SegmentTemplate"`
	SegmentList *mpdSegmentList     `xml:"SegmentList"`
}
type mpdSegmentTemplate struct {
	Media         string `xml:"media,attr"`
	Initialization string `xml:"initialization,attr"`
	StartNumber   int    `xml:"startNumber,attr"`
	Duration      int64  `xml:"duration,attr"`
	Timescale     int64  `xml:"timescale,attr"`
}
type mpdSegmentList struct {
	Initialization *mpdInit `xml:"Initialization"`
	SegmentURLs    []mpdSegURL `xml:"SegmentURL"`
}
type mpdInit struct {
	SourceURL string `xml:"sourceURL,attr"`
}
type mpdSegURL struct {
	Media string `xml:"media,attr"`
}

// $Number$ / $Number%05d$ / $N$ 都匹配，捕获格式串（如 Number%05d）。
var mpdNumberRe = regexp.MustCompile(`\$(Number[^$]*|N)\$`)

// ParseMPD 解析 MPD 文本，选带宽最高的 Representation，展开分片 URL。
func ParseMPD(xmlText, baseURL string) (DASHResult, error) {
	base, err := url.Parse(baseURL)
	if err != nil {
		return DASHResult{}, err
	}
	var doc mpdDoc
	if err := xml.Unmarshal([]byte(xmlText), &doc); err != nil {
		return DASHResult{}, fmt.Errorf("解析 MPD 失败: %w", err)
	}
	dur := parseISODuration(doc.Duration)

	var best *mpdRepresentation
	var bestBand int64 = -1
	for _, p := range doc.Periods {
		for _, as := range p.AdaptationSets {
			for i := range as.Representations {
				r := &as.Representations[i]
				if r.SegmentTpl == nil && (r.SegmentList == nil || len(r.SegmentList.SegmentURLs) == 0) {
					continue
				}
				if r.Bandwidth > bestBand {
					bestBand = r.Bandwidth
					best = r
				}
			}
		}
	}
	if best == nil {
		return DASHResult{}, fmt.Errorf("MPD 中无可用 Representation")
	}

	res := DASHResult{Duration: dur, Bandwidth: best.Bandwidth}
	repBase := base
	if strings.TrimSpace(best.BaseURL) != "" {
		if u, err := url.Parse(best.BaseURL); err == nil {
			repBase = base.ResolveReference(u)
		}
	}

	if best.SegmentList != nil && len(best.SegmentList.SegmentURLs) > 0 {
		if best.SegmentList.Initialization != nil {
			res.InitURL = absolute(repBase, best.SegmentList.Initialization.SourceURL)
		}
		for _, s := range best.SegmentList.SegmentURLs {
			if u := absolute(repBase, s.Media); u != "" {
				res.Segments = append(res.Segments, u)
			}
		}
		return res, nil
	}

	st := best.SegmentTpl
	if st == nil || st.Media == "" {
		return DASHResult{}, fmt.Errorf("Representation 无 SegmentTemplate/SegmentList")
	}
	if st.Initialization != "" {
		res.InitURL = absolute(repBase, st.Initialization)
	}
	count := segmentCount(st, dur)
	start := st.StartNumber
	if start <= 0 {
		start = 1
	}
	for i := 0; i < count; i++ {
		num := start + i
		name := mpdNumberRe.ReplaceAllStringFunc(st.Media, func(tag string) string {
			return formatMPDNumber(tag, num)
		})
		if u := absolute(repBase, name); u != "" {
			res.Segments = append(res.Segments, u)
		}
	}
	if len(res.Segments) == 0 {
		return DASHResult{}, fmt.Errorf("MPD 展开后无分片")
	}
	return res, nil
}

// formatMPDNumber 把 $Number$ / $Number%05d$ / $N$ 替换为具体序号（按宽度补零）。
func formatMPDNumber(tag string, num int) string {
	inner := strings.Trim(tag, "$")
	if inner == "N" || inner == "Number" {
		return strconv.Itoa(num)
	}
	// Number%05d → 宽度 5，零填充。
	width := 0
	if i := strings.IndexByte(inner, '%'); i >= 0 {
		spec := strings.TrimRight(inner[i+1:], "d") // "05d" → "05"
		if w, err := strconv.Atoi(spec); err == nil {
			width = w
		}
	}
	if width > 0 {
		return fmt.Sprintf("%0*d", width, num)
	}
	return strconv.Itoa(num)
}

func segmentCount(st *mpdSegmentTemplate, dur float64) int {
	if st.Duration <= 0 || st.Timescale <= 0 {
		return 10 // 无时长信息时的保守默认
	}
	segDur := float64(st.Duration) / float64(st.Timescale)
	if segDur <= 0 {
		return 10
	}
	if dur <= 0 {
		return 10
	}
	n := int(dur / segDur)
	if float64(n) < dur/segDur {
		n++
	}
	if n < 1 {
		n = 1
	}
	return n
}

// parseISODuration 解析 PT30S / PT1M30S / PT2H 等 ISO 8601 时长为秒。
func parseISODuration(s string) float64 {
	s = strings.TrimSpace(strings.ToUpper(s))
	if !strings.HasPrefix(s, "PT") {
		return 0
	}
	s = strings.TrimPrefix(s, "PT")
	var total float64
	num := ""
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= '0' && c <= '9' || c == '.' {
			num += string(c)
			continue
		}
		v, _ := strconv.ParseFloat(num, 64)
		switch c {
		case 'H':
			total += v * 3600
		case 'M':
			total += v * 60
		case 'S':
			total += v
		}
		num = ""
	}
	return total
}

// 供上层判断 URL 是否为 MPD。
func isMPDURL(raw string) bool {
	lower := strings.ToLower(raw)
	if i := strings.IndexAny(lower, "?#"); i >= 0 {
		lower = lower[:i]
	}
	return strings.HasSuffix(lower, ".mpd")
}
