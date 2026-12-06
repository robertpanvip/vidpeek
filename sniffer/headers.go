package sniffer

import (
	"bufio"
	"net/http"
	"os"
	"strings"
	"sync"
)

// 全局请求头注册表：用于给需要登录态的站点注入 Cookie / Authorization / Referer 等。
// 进程级生效，贯通 sniffer 抓取、HLS 下载、分片缓冲下载等所有网络链路。
// 用户局部传入的 Options.Header 优先级高于全局同名头。
var (
	globalHeaderMu sync.RWMutex
	globalHeaders  = map[string]string{}
)

func init() {
	// 环境变量快捷注入：GX_COOKIE="a=1; b=2"。
	if c := strings.TrimSpace(os.Getenv("GX_COOKIE")); c != "" {
		SetCookie(c)
	}
}

// SetGlobalHeader 设置单个全局请求头（空 value 表示删除）。
func SetGlobalHeader(key, value string) {
	key = strings.TrimSpace(key)
	if key == "" {
		return
	}
	globalHeaderMu.Lock()
	defer globalHeaderMu.Unlock()
	if value == "" {
		delete(globalHeaders, http.CanonicalHeaderKey(key))
		return
	}
	globalHeaders[http.CanonicalHeaderKey(key)] = value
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

// SetCookie 设置全局 Cookie 头。
func SetCookie(raw string) {
	SetGlobalHeader("Cookie", strings.TrimSpace(raw))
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
