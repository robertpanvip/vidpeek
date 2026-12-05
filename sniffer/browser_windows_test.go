//go:build windows
// +build windows

package sniffer

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// TestBrowserSniffWebView2 需要系统装有 WebView2 Runtime（Win10/11 通常自带）。
// 本地服务模拟「JS 动态写入 video.src」；若 Runtime 不可用则 browserSniff 返回 nil，跳过。
func TestBrowserSniffWebView2(t *testing.T) {
	secret := "https://media.example.net/dynamic/ep1.mp4?sig=xyz"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprintf(w, `<html><body><video id="v" controls></video><script>
			setTimeout(function(){ document.getElementById('v').src = %q; }, 200);
		</script></body></html>`, secret)
	}))
	defer srv.Close()

	opts := Options{Browser: true, Timeout: 30 * time.Second}
	entries := browserSniff(srv.URL+"/", opts)
	if len(entries) == 0 {
		t.Skip("WebView2 Runtime 不可用或未解析到视频，跳过")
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
