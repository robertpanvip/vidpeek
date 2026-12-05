//go:build !windows
// +build !windows

package sniffer

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// TestBrowserSniffHeadless 非 Windows 用 rod 无头浏览器兜底。
// 系统无 Chrome/Chromium 时 browserSniff 返回 nil，测试跳过。
func TestBrowserSniffHeadless(t *testing.T) {
	if rodBrowserBinary() == "" {
		t.Skip("未找到 Chrome/Chromium，跳过无头浏览器兜底测试")
	}
	secret := "https://media.example.net/dynamic/ep1.mp4?sig=xyz"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprintf(w, `<html><body><video id="v" controls></video><script>
			setTimeout(function(){ document.getElementById('v').src = %q; }, 200);
		</script></body></html>`, secret)
	}))
	defer srv.Close()

	entries := browserSniff(srv.URL+"/", Options{Browser: true, Timeout: 30 * time.Second})
	if len(entries) == 0 {
		t.Fatal("无头浏览器兜底应解析出 1 条动态 video.src")
	}
	found := false
	for _, e := range entries {
		if e.URL == secret && e.Format == "mp4" {
			found = true
		}
	}
	if !found {
		t.Fatalf("未找到动态写入的直链，实际: %+v", entries)
	}
}
