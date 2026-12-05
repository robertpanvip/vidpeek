package sniffer

// HLS/m3u8 playlist 解析。区分两层：
//   - master：#EXT-X-STREAM-INF 列出多码率变体，选带宽最高的一路；
//   - media ：#EXTINF 列出分片，#EXT-X-KEY 声明 AES-128 加密。
//
// 只做解析，不做下载；下载与 ffmpeg 合并由上层 bridge 负责。

import (
	"bufio"
	"fmt"
	"net/url"
	"regexp"
	"strconv"
	"strings"
)

// Variant 是 master playlist 里的一个码率变体。
type Variant struct {
	URL       string
	Bandwidth int
	Width     int
	Height    int
}

// HLSKey 是 #EXT-X-KEY 解密信息。
type HLSKey struct {
	Method string // AES-128 / NONE
	URI    string // 绝对化的 key 地址
	IV     string // 可选，十六进制
}

// Segment 是一个媒体分片。
type Segment struct {
	URI      string // 绝对化
	Duration float64
	Key      *HLSKey // 该分片使用的密钥（可能为 nil）
}

// Playlist 是解析后的 playlist。
type Playlist struct {
	IsMaster bool
	Variants []Variant
	Segments []Segment
	Version  int
}

var (
	attrRe2 = regexp.MustCompile(`([A-Z0-9-]+)=([^,]+)`)
	resRe   = regexp.MustCompile(`(\d+)x(\d+)`)
)

// ParseHLS 解析 m3u8 文本；baseURL 用于相对 URI 绝对化。
func ParseHLS(text, baseURL string) (Playlist, error) {
	base, err := url.Parse(baseURL)
	if err != nil {
		base = &url.URL{}
	}
	var pl Playlist
	sc := bufio.NewScanner(strings.NewReader(text))
	// m3u8 行不会很长，放宽到 1MiB 以容纳超长 query token。
	sc.Buffer(make([]byte, 64*1024), 1<<20)

	var pendingBandwidth, pendingWidth, pendingHeight int
	var pendingKey *HLSKey
	var pendingDuration float64
	hasExtInf := false

	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "#") {
			// 标签行
			switch {
			case strings.HasPrefix(line, "#EXT-X-VERSION:"):
				pl.Version, _ = strconv.Atoi(strings.TrimSpace(strings.TrimPrefix(line, "#EXT-X-VERSION:")))
			case strings.HasPrefix(line, "#EXT-X-STREAM-INF:"):
				pl.IsMaster = true
				pendingBandwidth, pendingWidth, pendingHeight = 0, 0, 0
				for _, m := range attrRe2.FindAllStringSubmatch(strings.TrimPrefix(line, "#EXT-X-STREAM-INF:"), -1) {
					k, v := m[1], strings.Trim(m[2], `"`)
					switch k {
					case "BANDWIDTH":
						pendingBandwidth, _ = strconv.Atoi(v)
					case "AVERAGE-BANDWIDTH":
						if pendingBandwidth == 0 {
							pendingBandwidth, _ = strconv.Atoi(v)
						}
					case "RESOLUTION":
						if r := resRe.FindStringSubmatch(v); len(r) == 3 {
							pendingWidth, _ = strconv.Atoi(r[1])
							pendingHeight, _ = strconv.Atoi(r[2])
						}
					}
				}
			case strings.HasPrefix(line, "#EXT-X-KEY:"):
				key := &HLSKey{}
				for _, m := range attrRe2.FindAllStringSubmatch(strings.TrimPrefix(line, "#EXT-X-KEY:"), -1) {
					k, v := m[1], strings.Trim(m[2], `"`)
					switch k {
					case "METHOD":
						key.Method = v
					case "URI":
						key.URI = absolute(base, v)
					case "IV":
						key.IV = v
					}
				}
				if strings.EqualFold(key.Method, "NONE") {
					pendingKey = nil
				} else {
					pendingKey = key
				}
			case strings.HasPrefix(line, "#EXTINF:"):
				val := strings.TrimSpace(strings.TrimPrefix(line, "#EXTINF:"))
				if i := strings.IndexByte(val, ','); i >= 0 {
					val = val[:i]
				}
				pendingDuration, _ = strconv.ParseFloat(val, 64)
				hasExtInf = true
			}
			continue
		}

		// URI 行
		u := absolute(base, line)
		if u == "" {
			continue
		}
		if hasExtInf {
			pl.Segments = append(pl.Segments, Segment{URI: u, Duration: pendingDuration, Key: pendingKey})
			hasExtInf = false
			pendingDuration = 0
		} else if pl.IsMaster && pendingBandwidth > 0 || (pl.IsMaster && strings.Contains(line, ".m3u8")) {
			pl.Variants = append(pl.Variants, Variant{URL: u, Bandwidth: pendingBandwidth, Width: pendingWidth, Height: pendingHeight})
			pendingBandwidth, pendingWidth, pendingHeight = 0, 0, 0
		}
	}
	if err := sc.Err(); err != nil {
		return pl, err
	}
	if !pl.IsMaster && len(pl.Segments) == 0 {
		return pl, fmt.Errorf("sniffer: m3u8 既无变体也无分片: %s", baseURL)
	}
	return pl, nil
}

// BestVariant 选出带宽最高的变体（同带宽取分辨率最大者）。
func (p Playlist) BestVariant() (Variant, bool) {
	if len(p.Variants) == 0 {
		return Variant{}, false
	}
	best := p.Variants[0]
	for _, v := range p.Variants[1:] {
		if v.Bandwidth > best.Bandwidth ||
			(v.Bandwidth == best.Bandwidth && v.Width*v.Height > best.Width*best.Height) {
			best = v
		}
	}
	return best, true
}

// IsEncrypted 是否任一分片使用 AES-128 加密。
func (p Playlist) IsEncrypted() bool {
	for _, s := range p.Segments {
		if s.Key != nil && strings.EqualFold(s.Key.Method, "AES-128") {
			return true
		}
	}
	return false
}
