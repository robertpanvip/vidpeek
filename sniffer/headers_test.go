package sniffer

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestGlobalHeaders(t *testing.T) {
	ClearGlobalHeaders()
	defer ClearGlobalHeaders()

	SetGlobalHeader("Cookie", "session=abc")
	SetGlobalHeader("Referer", "https://site.test/")
	h := GlobalHeaders()
	if h["Cookie"] != "session=abc" || h["Referer"] != "https://site.test/" {
		t.Fatalf("GlobalHeaders=%v", h)
	}
	// 返回副本，调用方修改不应污染全局。
	h["Cookie"] = "tampered"
	if GlobalHeaders()["Cookie"] != "session=abc" {
		t.Fatal("GlobalHeaders 返回了内部 map，被外部篡改")
	}
}

func TestGlobalHeadersAppliedToFetch(t *testing.T) {
	ClearGlobalHeaders()
	defer ClearGlobalHeaders()
	SetGlobalHeader("Cookie", "session=xyz")
	SetGlobalHeader("X-Token", "tk-1")

	var got http.Header
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Clone()
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte(`<title>Test</title>`))
	}))
	defer srv.Close()

	if _, err := FetchTitle(srv.URL, Options{Timeout: 3 * time.Second}); err != nil {
		t.Fatalf("FetchTitle: %v", err)
	}
	if got.Get("Cookie") != "session=xyz" || got.Get("X-Token") != "tk-1" {
		t.Fatalf("全局 Header 未应用到请求: cookie=%q token=%q", got.Get("Cookie"), got.Get("X-Token"))
	}
}

func TestMergedHeadersLocalOverridesGlobal(t *testing.T) {
	ClearGlobalHeaders()
	defer ClearGlobalHeaders()
	SetGlobalHeader("Cookie", "global=1")
	SetGlobalHeader("X-Only-Global", "g")
	merged := MergedHeaders(map[string]string{"Cookie": "local=2", "X-Only-Local": "l"})
	if merged["Cookie"] != "local=2" || merged["X-Only-Global"] != "g" || merged["X-Only-Local"] != "l" {
		t.Fatalf("MergedHeaders=%v", merged)
	}
}

func TestSetCookie(t *testing.T) {
	ClearGlobalHeaders()
	defer ClearGlobalHeaders()
	SetCookie("a=1; b=2")
	if GlobalHeaders()["Cookie"] != "a=1; b=2" {
		t.Fatalf("SetCookie 失败: %v", GlobalHeaders())
	}
}

func TestLoadCookiesFromFile(t *testing.T) {
	ClearGlobalHeaders()
	defer ClearGlobalHeaders()
	dir := t.TempDir()
	path := filepath.Join(dir, "cookies.txt")
	// Netscape cookie 文件格式（#HttpOnly_ 前缀 + 制表符分隔）。
	content := "# Netscape HTTP Cookie File\n" +
		"example.com\tTRUE\t/\tTRUE\t1893456000\tuid\t12345\n" +
		"#HttpOnly_.example.com\tTRUE\t/\tTRUE\t1893456000\tsid\tabcdef\n"
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := LoadCookiesFromFile(path); err != nil {
		t.Fatalf("LoadCookiesFromFile: %v", err)
	}
	cookie := GlobalHeaders()["Cookie"]
	if !strings.Contains(cookie, "uid=12345") || !strings.Contains(cookie, "sid=abcdef") {
		t.Fatalf("cookie 文件解析结果: %q", cookie)
	}
}

// 评审 P1 回归：Cookie 与 Authorization 归属域必须独立维护。
// SetGlobalHeader("Authorization", ...) 不得清空 Cookie 的归属域，
// 否则 A 站 Cookie 恢复全局携带、泄漏给第三方 CDN。
func TestScopedHeadersCredentialDomainsIndependent(t *testing.T) {
	ClearGlobalHeaders()
	defer ClearGlobalHeaders()

	SetCookieFor("site-a.com", "sid=123")
	SetGlobalHeader("Authorization", "Bearer t") // 无域设置：只清 Authorization 自己的域，Cookie 域不动
	h := ScopedHeadersFor("https://cdn.other-cdn.net/seg.ts", nil)
	if h["Cookie"] != "" {
		t.Fatalf("第三方 CDN 携带了 A 站 Cookie（Authorization 覆盖了 Cookie 域）: %q", h["Cookie"])
	}
	// Authorization 无归属域：保持旧口径全局携带（不在本次修复范围内）。
	if h["Authorization"] != "Bearer t" {
		t.Fatalf("无域 Authorization 应全局携带: %q", h["Authorization"])
	}
	hA := ScopedHeadersFor("https://www.site-a.com/page", nil)
	if hA["Cookie"] != "sid=123" {
		t.Fatalf("同站 Cookie 丢失: %q", hA["Cookie"])
	}

	// 再验证反向边界：SetCookieFor 不影响 Authorization 的归属域判断，
	// 且 Cookie 归属域经历 Authorization 设置后依旧生效。
	SetCookieFor("site-a.com", "sid=456")
	if h2 := ScopedHeadersFor("https://cdn.other-cdn.net/x", nil); h2["Cookie"] != "" {
		t.Fatalf("Cookie 域被 Authorization 重置: %q", h2["Cookie"])
	}
	if h3 := ScopedHeadersFor("https://www.site-a.com/", nil); h3["Cookie"] != "sid=456" {
		t.Fatalf("同站 Cookie 丢失(2): %q", h3["Cookie"])
	}
}
