package sniffer

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"
)

// TestBrowserSniff 需要系统有 Chrome/Chromium；本地服务模拟「JS 动态写入 video.src」。
// 若环境无浏览器则自动跳过。
func TestBrowserSniff(t *testing.T) {
	if browserBinary() == "" {
		t.Skip("未找到 Chrome/Chromium，跳过浏览器兜底测试")
	}
	secret := "https://media.example.net/dynamic/ep1.mp4?sig=xyz"
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		// 页面本身没有 src，靠 JS 在 200ms 后动态设置（模拟加密站点的运行时解密）。
		fmt.Fprintf(w, `<html><body><video id="v" controls></video><script>
			setTimeout(function(){ document.getElementById('v').src = %q; }, 200);
		</script></body></html>`, secret)
	}))
	defer srv.Close()

	opts := Options{Browser: true, Timeout: 25 * time.Second}
	entries := browserSniff(srv.URL+"/", opts)
	if len(entries) == 0 {
		t.Fatal("浏览器兜底应解析出 1 条动态 video.src")
	}
	found := false
	for _, e := range entries {
		if e.URL == secret {
			found = true
			if e.Format != "mp4" {
				t.Fatalf("格式应为 mp4, got %s", e.Format)
			}
		}
	}
	if !found {
		t.Fatalf("未找到动态写入的直链，实际: %+v", entries)
	}
}

// TestBrowserEnabled 校验开关逻辑。
func TestBrowserEnabled(t *testing.T) {
	os.Unsetenv("GX_SNIFF_BROWSER")
	if browserEnabled(Options{}) {
		t.Fatal("默认应关闭浏览器兜底")
	}
	if !browserEnabled(Options{Browser: true}) {
		t.Fatal("Options.Browser=true 应启用")
	}
	os.Setenv("GX_SNIFF_BROWSER", "1")
	defer os.Unsetenv("GX_SNIFF_BROWSER")
	if !browserEnabled(Options{}) {
		t.Fatal("GX_SNIFF_BROWSER=1 应启用")
	}
}
