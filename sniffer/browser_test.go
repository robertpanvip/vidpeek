package sniffer

import (
	"os"
	"testing"
)

// TestBrowserEnabled 校验开关逻辑（平台无关）。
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

// TestBrowserCollector 校验扫描结果的过滤、去重与转换（平台无关）。
func TestBrowserCollector(t *testing.T) {
	c := newBrowserCollector()
	c.absorb(browserScanResult{
		Videos: []string{
			"https://cdn.example.net/a.mp4",
			"  https://cdn.example.net/a.mp4  ", // 去空格后重复
			"blob:https://example.net/uuid",     // blob 过滤
			"data:video/mp4;base64,AAAA",        // data 过滤
			"https://cdn.example.net/x.jpg",     // 非视频过滤
			"https://cdn.example.net/dynamic?id=1&mime_type=video_mp4", // mime_type 直链
			"https://cdn.example.net/live/index.m3u8",                  // hls
		},
		Frames: []string{
			"https://example.net/player/embed.html", // 疑似播放器
			"/play/2.html",                          // 相对、非播放器
			"",
		},
	}, "browser-webview2")

	entries := c.entries()
	if len(entries) != 3 {
		t.Fatalf("期望 3 条去重视频，实际 %d: %+v", len(entries), entries)
	}
	byURL := map[string]Entry{}
	for _, e := range entries {
		byURL[e.URL] = e
	}
	if e, ok := byURL["https://cdn.example.net/a.mp4"]; !ok || e.Format != "mp4" {
		t.Fatalf("mp4 直链缺失或格式错误: %+v", e)
	}
	if e, ok := byURL["https://cdn.example.net/live/index.m3u8"]; !ok || e.Format != "m3u8" {
		t.Fatalf("m3u8 直链缺失或格式错误: %+v", e)
	}
	if e, ok := byURL["https://cdn.example.net/dynamic?id=1&mime_type=video_mp4"]; !ok || e.Format != "mp4" {
		t.Fatalf("mime_type 直链缺失或格式错误: %+v", e)
	}
	for _, e := range entries {
		if e.Source != "browser-webview2" {
			t.Fatalf("来源标记错误: %+v", e)
		}
	}

	frames := c.playerFrames("https://example.net/anime/1.html")
	if len(frames) != 1 || frames[0] != "https://example.net/player/embed.html" {
		t.Fatalf("播放器 iframe 提取错误: %+v", frames)
	}
}

// TestIsPlayerFrame 校验播放器 iframe 识别（平台无关）。
func TestIsPlayerFrame(t *testing.T) {
	cases := map[string]bool{
		"https://x.com/player/embed.html": true,
		"https://x.com/v2player/?id=1":    true,
		"https://x.com/play.php?id=2":     true,
		"https://x.com/index.m3u8":        true,
		"https://x.com/about.html":        false,
	}
	for raw, want := range cases {
		if got := isPlayerFrame(raw); got != want {
			t.Fatalf("isPlayerFrame(%q) = %v, want %v", raw, got, want)
		}
	}
}
