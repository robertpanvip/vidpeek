package sniffer

import (
	"bufio"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
)

// 全局请求头注册表：用于给需要登录态的站点注入 Cookie / Authorization / Referer 等。
// 进程级生效，贯通 sniffer 抓取、HLS 下载、分片缓冲下载等所有网络链路。
// 用户局部传入的 Options.Header 优先级高于全局同名头。
//
// 安全边界（按域隔离）：SetCookieFor 会记录这批凭据属于哪个站点域。ScopedHeadersFor
// 在向目标 URL 发请求时按域过滤——Cookie/Authorization 只在同站（目标 host 等于
// 注册域或为其子域）时携带，杜绝 A 站登录态泄漏给清单里指向的第三方 CDN。
var (
	globalHeaderMu sync.RWMutex
	globalHeaders  = map[string]string{}
	cookieDomain   string // 全局凭据的归属域（空 = 未记录，按旧口径全局携带）
)

func init() {
	// 环境变量快捷注入：GX_COOKIE="a=1; b=2"。
	if c := strings.TrimSpace(os.Getenv("GX_COOKIE")); c != "" {
		SetCookie(c)
	}
}

// SetGlobalHeader 设置单个全局请求头（空 value 表示删除）。
// 直接无域设置 Cookie/Authorization 表示调用方未声明归属域：清除归属域记录，
// 恢复「全局携带」旧口径（与 GX_COOKIE/文件导入一致）。
func SetGlobalHeader(key, value string) {
	key = strings.TrimSpace(key)
	if key == "" {
		return
	}
	globalHeaderMu.Lock()
	defer globalHeaderMu.Unlock()
	ck := http.CanonicalHeaderKey(key)
	if ck == "Cookie" || ck == "Authorization" {
		cookieDomain = ""
	}
	if value == "" {
		delete(globalHeaders, ck)
		return
	}
	globalHeaders[ck] = value
}

// SetGlobalHeaders 批量设置全局请求头。
func SetGlobalHeaders(h map[string]string) {
	for k, v := range h {
		SetGlobalHeader(k, v)
	}
}

// ClearGlobalHeaders 清空所有全局请求头（测试与切换站点时用）。
func ClearGlobalHeaders() {
	globalHeaderMu.Lock()
	defer globalHeaderMu.Unlock()
	globalHeaders = map[string]string{}
	cookieDomain = ""
}

// GlobalHeaders 返回全局请求头的副本（调用方修改不影响内部状态）。
func GlobalHeaders() map[string]string {
	globalHeaderMu.RLock()
	defer globalHeaderMu.RUnlock()
	out := make(map[string]string, len(globalHeaders))
	for k, v := range globalHeaders {
		out[k] = v
	}
	return out
}

// MergedHeaders 合并全局头与局部头：局部同名头覆盖全局。
// 返回的 map 是新副本，可直接传给 Options.Header 或 req.Header.Set。
func MergedHeaders(local map[string]string) map[string]string {
	out := GlobalHeaders()
	for k, v := range local {
		out[http.CanonicalHeaderKey(strings.TrimSpace(k))] = v
	}
	return out
}

// SetCookie 设置全局 Cookie 头（无归属域：向所有目标携带，保持 GX_COOKIE/文件导入的旧口径）。
func SetCookie(raw string) {
	globalHeaderMu.Lock()
	defer globalHeaderMu.Unlock()
	cookieDomain = ""
	v := strings.TrimSpace(raw)
	if v == "" {
		delete(globalHeaders, http.CanonicalHeaderKey("Cookie"))
		return
	}
	globalHeaders[http.CanonicalHeaderKey("Cookie")] = v
}

// SetCookieFor 设置带归属域的全局 Cookie 头：仅向该域（及其子域）发送。
// 浏览器 Cookie 同步走这里——同步的是哪个站点的登录态就是哪个站点。
func SetCookieFor(domain, raw string) {
	globalHeaderMu.Lock()
	defer globalHeaderMu.Unlock()
	cookieDomain = strings.TrimPrefix(strings.ToLower(strings.TrimSpace(domain)), "www.")
	v := strings.TrimSpace(raw)
	if v == "" {
		delete(globalHeaders, http.CanonicalHeaderKey("Cookie"))
		return
	}
	globalHeaders[http.CanonicalHeaderKey("Cookie")] = v
}

// sameSiteHost 判断目标 host 是否属于注册域（等于或为其子域）。
func sameSiteHost(host, domain string) bool {
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	if host == "" || domain == "" {
		return false
	}
	return host == domain || strings.HasSuffix(host, "."+domain)
}

// ScopedHeadersFor 合并全局头与局部头（局部优先），并按目标 URL 做凭据域过滤：
// 目标 host 不属于 Cookie 归属域时剔除 Cookie 与 Authorization——站点 A 的登录态
// 不得随分片请求发给清单引用的第三方 CDN。Referer/UA 等非凭据头不受影响
// （CDN 防盗链往往要求源站 Referer）。无归属域（GX_COOKIE/文件导入）保持旧口径全发。
func ScopedHeadersFor(targetURL string, local map[string]string) map[string]string {
	out := MergedHeaders(local)
	globalHeaderMu.Lock()
	domain := cookieDomain
	globalHeaderMu.Unlock()
	if domain == "" {
		return out
	}
	host := ""
	if u, err := url.Parse(targetURL); err == nil {
		host = u.Hostname()
	}
	if sameSiteHost(host, domain) {
		return out
	}
	delete(out, "Cookie")
	delete(out, "Authorization")
	return out
}

// LoadCookiesFromFile 从 Netscape/Mozilla cookie 文件读取 Cookie 并合并进全局 Cookie 头。
// 兼容 Chrome/Edge/Firefox 导出的格式，忽略 # 注释与 #HttpOnly_ 前缀行。
func LoadCookiesFromFile(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()

	var pairs []string
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") && !strings.HasPrefix(line, "#HttpOnly_") {
			continue
		}
		line = strings.TrimPrefix(line, "#HttpOnly_")
		// 格式：domain, flag, path, secure, expiry, name, value（制表符分隔）。
		fields := strings.Split(line, "\t")
		if len(fields) < 7 {
			continue
		}
		name, value := strings.TrimSpace(fields[5]), strings.TrimSpace(fields[6])
		if name == "" {
			continue
		}
		pairs = append(pairs, name+"="+value)
	}
	if err := scanner.Err(); err != nil {
		return err
	}
	if len(pairs) > 0 {
		SetCookie(strings.Join(pairs, "; "))
	}
	return nil
}
