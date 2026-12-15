package sniffer

// 苹果 CMS（maccms）+ 第三方加密播放器（v2player/233dm 一类）的播放源解析。
//
// 这类站点的页面里没有直接的 <video>/m3u8，真实地址藏在四层之后：
//   1) 页面内联 var player_aaaa={...}：url 字段是 %xx 编码的资源 ID；
//   2) /static/player/<from>.js 里给出第三方播放器域名（如 art.v2player.top:8989）；
//   3) 第三方 /player/ iframe 里有 playData(cipher, iv)；
//   4) AES-CBC 解密 cipher 得到真实直链。
//
// 本文件把这条链路实现为 Fetch 的兜底增强：普通正则解析为空时才尝试，
// 非此类站点安全返回 nil，不影响既有行为。

import (
	"crypto/aes"
	"crypto/cipher"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// maccmsKey 是 v2player 播放器 common.js 里解出的 AES 密钥（ASCII）。
// 若某站点换用另一套播放器，可按需覆盖。
var maccmsKey = "ABABEF777999CCCD"

var (
	playerAAARe  = regexp.MustCompile(`(?s)var\s+player_aaaa\s*=\s*(\{.*?\})\s*(?:;|</script>)`)
	d4ddyRe      = regexp.MustCompile(`(?s)var\s+d4ddy\s*=\s*(\{.*?\})\s*;`)
	playerJSRe   = regexp.MustCompile(`(?i)<script[^>]+src=["']([^"']*/static/player/[^"']+\.js)[^"']*["']`)
	playerBaseRe = regexp.MustCompile(`(?i)src=["'](https?://[^"']+/player/)\?`)
	playDataRe   = regexp.MustCompile(`playData\(\s*'([^']+)'\s*,\s*'([^']+)'\s*\)`)
)

// ResolveMaccms 尝试解析苹果 CMS 加密播放链路；pageBody 是页面 HTML。
// 返回解密后的直链候选；非此类站点或任一步失败返回 nil。
func ResolveMaccms(pageURL string, pageBody []byte, opts Options) []Entry {
	htmlText := string(pageBody)

	// 1) player_aaaa
	m := playerAAARe.FindStringSubmatch(htmlText)
	if len(m) < 2 {
		return nil
	}
	var aaa struct {
		URL      string `json:"url"`
		From     string `json:"from"`
		ID       string `json:"id"`
		Sid      int    `json:"sid"`
		Nid      int    `json:"nid"`
		LinkNext string `json:"link_next"`
		VodData  struct {
			Name string `json:"vod_name"`
		} `json:"vod_data"`
	}
	if err := json.Unmarshal([]byte(m[1]), &aaa); err != nil {
		return nil
	}
	if aaa.URL == "" {
		return nil
	}
	// url 字段是 %xx / %uXXXX 混合编码。解开后有两种情况：
	//   1) 已是完整 http(s) 媒体直链（苹果CMS「直链」模式，如 omofuna）——直接返回；
	//   2) 资源 ID——继续走第三方播放器 AES 解密链路。
	resourceID := unescapePercent(aaa.URL)
	if resourceID == "" {
		return nil
	}
	if strings.HasPrefix(resourceID, "http://") || strings.HasPrefix(resourceID, "https://") {
		label := aaa.VodData.Name
		if label == "" {
			label = labelOf(resourceID)
		}
		return []Entry{{URL: resourceID, Format: formatOf(resourceID), Source: "encrypted", Label: label}}
	}

	base, err := url.Parse(pageURL)
	if err != nil || base.Scheme == "" || base.Host == "" {
		return nil
	}
	origin := base.Scheme + "://" + base.Host

	// 2) dmid（弹幕/播放器 id）
	dmid := ""
	if dm := d4ddyRe.FindStringSubmatch(htmlText); len(dm) >= 2 {
		var obj map[string]any
		if json.Unmarshal([]byte(dm[1]), &obj) == nil {
			if v, ok := obj["dmid"]; ok {
				dmid = fmt.Sprint(v)
			}
		}
	}

	// 3) 播放器脚本 → 第三方播放器域名
	from := aaa.From
	if from == "" {
		from = "mp4"
	}
	jsPath := "/static/player/" + from + ".js"
	if jm := playerJSRe.FindStringSubmatch(htmlText); len(jm) >= 2 {
		jsPath = jm[1]
	}
	jsURL := resolveURL(base, jsPath)
	jsBody, err := fetchRaw(jsURL, opts)
	if err != nil {
		return nil
	}
	bm := playerBaseRe.FindStringSubmatch(string(jsBody))
	if len(bm) < 2 {
		return nil
	}
	playerBase := bm[1]

	// 4) 构造 iframe URL，抓取 playData 参数
	q := url.Values{}
	q.Set("url", resourceID)
	if dmid != "" {
		q.Set("dmid", dmid)
	}
	q.Set("next", resolveURL(base, aaa.LinkNext))
	q.Set("name", aaa.VodData.Name)
	q.Set("sid", fmt.Sprint(aaa.Sid))
	q.Set("nid", fmt.Sprint(aaa.Nid))
	q.Set("h", origin)
	// 用 ; 分隔避免 QueryEscape 把参数塞错，直接拼在 ? 后。
	iframeURL := playerBase + "?" + q.Encode()
	iframeBody, err := fetchRaw(iframeURL, opts)
	if err != nil {
		return nil
	}
	pm := playDataRe.FindStringSubmatch(string(iframeBody))
	if len(pm) < 3 {
		return nil
	}

	// 5) AES-CBC 解密
	plain, err := aesCBCDecrypt(pm[1], pm[2], maccmsKey)
	if err != nil || !strings.HasPrefix(plain, "http") {
		return nil
	}
	label := aaa.VodData.Name
	if label == "" {
		label = labelOf(plain)
	}
	return []Entry{{URL: plain, Format: formatOf(plain), Source: "encrypted", Label: label}}
}

// fetchRaw 用与 fetchHTML 一致的 UA/超时/自定义 client 抓取任意 URL。
func fetchRaw(rawURL string, opts Options) ([]byte, error) {
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = 12 * time.Second
	}
	ua := opts.UserAgent
	if ua == "" {
		ua = defaultUA
	}
	client := opts.Client
	if client == nil {
		client = &http.Client{Timeout: timeout}
	}
	req, err := http.NewRequest(http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", ua)
	req.Header.Set("Referer", rawURL)
	for k, v := range opts.Header {
		req.Header.Set(k, v)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return io.ReadAll(io.LimitReader(resp.Body, 4<<20))
}

// percentUnicodeRe 匹配 %uXXXX（JS encodeURIComponent 的 Unicode 扩展，
// 苹果CMS 用它编码中文路径，如 %u7B2C%30%31%u96C6 = "第01集"）。
var percentUnicodeRe = regexp.MustCompile(`(?i)%u([0-9a-f]{4})`)

// unescapePercent 处理 %xx 与 %uXXXX 混合编码。
// url.PathUnescape 只认 %xx，对 %uXXXX 会原样保留，导致中文路径解码失败。
func unescapePercent(s string) string {
	s = percentUnicodeRe.ReplaceAllStringFunc(s, func(m string) string {
		v, err := strconv.ParseUint(m[2:], 16, 16)
		if err != nil {
			return m
		}
		return string(rune(v))
	})
	out, err := url.PathUnescape(s)
	if err != nil {
		return ""
	}
	return out
}

// resolveURL 把绝对/协议相对/相对地址基于 base 绝对化。
func resolveURL(base *url.URL, raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if strings.HasPrefix(raw, "//") {
		raw = base.Scheme + ":" + raw
	}
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return base.ResolveReference(u).String()
}

// aesCBCDecrypt 解密 playData：cipher 为 base64，iv 为 hex 字符串，PKCS7 去填充。
func aesCBCDecrypt(cipherB64, ivHex, key string) (string, error) {
	ct, err := base64.StdEncoding.DecodeString(cipherB64)
	if err != nil {
		// 兼容 URL 安全 base64。
		ct, err = base64.URLEncoding.DecodeString(cipherB64)
		if err != nil {
			return "", err
		}
	}
	iv, err := hex.DecodeString(ivHex)
	if err != nil {
		iv = []byte(ivHex) // 少数实现直接传 ASCII IV
	}
	block, err := aes.NewCipher([]byte(key))
	if err != nil {
		return "", err
	}
	if len(iv) != block.BlockSize() || len(ct) == 0 || len(ct)%block.BlockSize() != 0 {
		return "", fmt.Errorf("非法密文/IV 长度")
	}
	pt := make([]byte, len(ct))
	cipher.NewCBCDecrypter(block, iv).CryptBlocks(pt, ct)
	pad := int(pt[len(pt)-1])
	if pad > 0 && pad <= block.BlockSize() && pad <= len(pt) {
		pt = pt[:len(pt)-pad]
	}
	return string(pt), nil
}
