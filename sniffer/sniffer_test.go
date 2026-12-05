package sniffer

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestExtractVideoAndSourceTags(t *testing.T) {
	page := `<html><body>
		<video src="/media/a.mp4" controls></video>
		<video><source src="https://cdn.example.com/b.webm" type="video/webm"><source src="c.m3u8"></video>
		<a href="https://x.test/d.mov">download</a>
	</body></html>`
	got := Extract(page, "https://site.test/post/index.html")
	urls := map[string]Entry{}
	for _, e := range got {
		urls[e.URL] = e
	}
	want := []string{
		"https://site.test/media/a.mp4",
		"https://cdn.example.com/b.webm",
		"https://site.test/post/c.m3u8",
		"https://x.test/d.mov",
	}
	for _, w := range want {
		e, ok := urls[w]
		if !ok {
			t.Fatalf("缺少候选 %s，实际=%+v", w, got)
		}
		if e.Format == "" || e.Label == "" {
			t.Errorf("%s 的 format/label 不应为空: %+v", w, e)
		}
	}
	if len(got) != len(want) {
		t.Fatalf("候选数量=%d，期望 %d: %+v", len(got), len(want), got)
	}
}

func TestExtractInlineJSAndDedup(t *testing.T) {
	page := `<script>
		var cfg = {url: "https://cdn.test/video/movie.mp4?v=2", title: "Movie"};
		var stream = "https://cdn.test/live/index.m3u8";
	</script>
	<video src="https://cdn.test/video/movie.mp4?v=2"></video>`
	got := Extract(page, "https://site.test/")
	seen := map[string]bool{}
	for _, e := range got {
		if seen[e.URL] {
			t.Fatalf("重复候选 %s", e.URL)
		}
		seen[e.URL] = true
	}
	if !seen["https://cdn.test/video/movie.mp4?v=2"] {
		t.Errorf("内联 mp4 未提取: %+v", got)
	}
	if !seen["https://cdn.test/live/index.m3u8"] {
		t.Errorf("内联 m3u8 未提取: %+v", got)
	}
	// 同一 URL 既在 video 标签又在 JS，取更高优先级 video。
	for _, e := range got {
		if e.URL == "https://cdn.test/video/movie.mp4?v=2" && e.Source != "video" {
			t.Errorf("去重后应保留 video 来源, got %q", e.Source)
		}
	}
}

func TestExtractHTMLUnescape(t *testing.T) {
	page := `<a href="https://cdn.test/a.mp4?x=1&amp;y=2">x</a>`
	got := Extract(page, "https://site.test/")
	if len(got) != 1 || !strings.Contains(got[0].URL, "y=2") || strings.Contains(got[0].URL, "&amp;") {
		t.Fatalf("HTML 实体未解码: %+v", got)
	}
}

func TestExtractIgnoresNonVideo(t *testing.T) {
	page := `<img src="https://cdn.test/pic.png"><a href="https://cdn.test/doc.pdf">pdf</a>
	         <script src="https://cdn.test/app.js"></script>`
	if got := Extract(page, "https://site.test/"); len(got) != 0 {
		t.Fatalf("不应提取到非视频: %+v", got)
	}
}

func TestExtractDirect(t *testing.T) {
	e, ok := ExtractDirect("https://cdn.test/clip.MP4?token=abc")
	if !ok || e.Format != "mp4" || e.Source != "direct" {
		t.Fatalf("直链判断失败: %+v ok=%v", e, ok)
	}
	if _, ok := ExtractDirect("https://cdn.test/page.html"); ok {
		t.Fatal("html 不应被判为直链")
	}
}

func TestFetchWithServer(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/watch" {
			w.Header().Set("Content-Type", "text/html")
			fmt.Fprint(w, `<video src="/videos/sample.mp4"></video>`)
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	got, err := Fetch(srv.URL+"/watch", Options{Timeout: 3 * time.Second})
	if err != nil {
		t.Fatalf("Fetch 失败: %v", err)
	}
	want := srv.URL + "/videos/sample.mp4"
	if len(got) != 1 || got[0].URL != want {
		t.Fatalf("Fetch 结果=%+v, 期望 %s", got, want)
	}
}

func TestFetchHTTPError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "nope", http.StatusNotFound)
	}))
	defer srv.Close()
	if _, err := Fetch(srv.URL, Options{Timeout: 3 * time.Second}); err == nil {
		t.Fatal("404 应返回错误")
	}
}

func TestHumanBytes(t *testing.T) {
	cases := map[float64]string{
		0: "0 B/s", 512: "512.0 B/s", 2048: "2.0 KB/s", 5 << 20: "5.0 MB/s",
	}
	for in, want := range cases {
		if got := HumanBytes(in); got != want {
			t.Errorf("HumanBytes(%v)=%q, want %q", in, got, want)
		}
	}
}
