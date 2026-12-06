package sniffer

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// TestFetchWithTrace_Priority 验证多策略按优先级串联，命中即停。
func TestFetchWithTrace_Priority(t *testing.T) {
	// 页面只有普通 <video> 标签（无结构化数据），应由 html 策略命中。
	html := `<html><body><video src="/from-tag.mp4"></video></body></html>`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte(html))
	}))
	defer srv.Close()

	res, err := FetchWithTrace(srv.URL+"/watch", Options{Timeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	if res.Resolver != "html" {
		t.Errorf("应由 html 策略命中，got %q", res.Resolver)
	}
	if len(res.Entries) != 1 || !strings.Contains(res.Entries[0].URL, "from-tag.mp4") {
		t.Errorf("应命中 <video> 标签的直链，got %+v", res.Entries)
	}
	// 命中即停：steps 里不应有后续策略。
	for _, s := range res.Steps {
		if s.Name == "maccms" || s.Name == "browser" {
			t.Errorf("命中后不应再执行 %s 策略，steps=%+v", s.Name, res.Steps)
		}
	}
}

// TestFetchWithTrace_StructuredBeforeHTML 验证精确的结构化策略优先于宽泛的 html 正则。
func TestFetchWithTrace_StructuredBeforeHTML(t *testing.T) {
	// 页面同时含 og:video 和 <video>：structured 应优先命中，来源标记为结构化数据。
	html := `<html><head><meta property="og:video" content="/from-og.mp4"></head>
	<body><video src="/from-tag.mp4"></video></body></html>`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(html))
	}))
	defer srv.Close()

	res, err := FetchWithTrace(srv.URL+"/p", Options{Timeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	if res.Resolver != "structured" {
		t.Fatalf("structured 应优先于 html，got %q steps=%+v", res.Resolver, res.Steps)
	}
	found := false
	for _, e := range res.Entries {
		if strings.Contains(e.URL, "from-og.mp4") {
			found = true
		}
	}
	if !found {
		t.Errorf("应命中 og:video 的直链，got %+v", res.Entries)
	}
}

// TestFetchWithTrace_Structured 验证纯 HTTP 结构化解析（JSON-LD/og:video/内嵌播放列表）。
func TestFetchWithTrace_Structured(t *testing.T) {
	cases := []struct {
		name, body, wantURL string
	}{
		{
			"og:video",
			`<html><head><meta property="og:video:url" content="https://cdn.test/show/v.mp4"></head></html>`,
			"https://cdn.test/show/v.mp4",
		},
		{
			"内嵌播放列表",
			`<html><script>var cfg={src:"https://cdn.test/live/index.m3u8"};</script></html>`,
			"https://cdn.test/live/index.m3u8",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = w.Write([]byte(c.body))
			}))
			defer srv.Close()
			res, err := FetchWithTrace(srv.URL+"/p", Options{Timeout: 5 * time.Second})
			if err != nil {
				t.Fatal(err)
			}
			if res.Resolver != "structured" {
				t.Fatalf("应由 structured 策略命中，got %q steps=%+v", res.Resolver, res.Steps)
			}
			found := false
			for _, e := range res.Entries {
				if e.URL == c.wantURL {
					found = true
				}
			}
			if !found {
				t.Errorf("期望候选 %q，got %+v", c.wantURL, res.Entries)
			}
		})
	}
}

// TestFetchWithTrace_NoBrowserWhenHit 验证命中纯 HTTP 策略时不启动浏览器。
func TestFetchWithTrace_NoBrowserWhenHit(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`<video src="/movie.mp4"></video>`))
	}))
	defer srv.Close()

	res, err := FetchWithTrace(srv.URL+"/v", Options{Timeout: 5 * time.Second, Browser: true})
	if err != nil {
		t.Fatal(err)
	}
	if res.Resolver == "browser" {
		t.Errorf("纯 HTTP 已命中，不应走浏览器兜底")
	}
	for _, s := range res.Steps {
		if s.Name == "browser" {
			t.Fatalf("浏览器策略不应被执行，steps=%+v", res.Steps)
		}
	}
}

// TestFetchWithTrace_Direct 验证直链输入不抓 HTML、直接命中 direct。
func TestFetchWithTrace_Direct(t *testing.T) {
	res, err := FetchWithTrace("https://cdn.test/movie.mp4", Options{Timeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	if res.Resolver != "direct" || len(res.Entries) != 1 {
		t.Fatalf("直链应命中 direct，got %+v", res)
	}
	if len(res.Steps) != 1 || res.Steps[0].Name != "direct" {
		t.Errorf("直链应只执行 direct 策略，steps=%+v", res.Steps)
	}
}

// TestResolverLabel 验证中文展示名映射。
func TestResolverLabel(t *testing.T) {
	cases := map[string]string{
		"direct": "直链", "html": "页面标签", "structured": "结构化数据",
		"maccms": "苹果CMS加密", "hls-dash": "HLS/DASH清单", "browser": "浏览器渲染",
		"weird": "weird",
	}
	for in, want := range cases {
		if got := ResolverLabel(in); got != want {
			t.Errorf("ResolverLabel(%q) = %q, want %q", in, got, want)
		}
	}
}

// TestFetchWithTrace_ReusesBody 验证 FetchWithTrace 把抓到的 HTML 回传在结果里，
// 调用方可从同一份 body 提取剧集/剧名，避免为每件事各抓一遍页面（三次往返）。
func TestFetchWithTrace_ReusesBody(t *testing.T) {
	var hits int32
	page := `<html><head><title>牧神记 第3集 - Omofun动漫</title></head><body>
	<a href="/play/1.html">第1集</a><a href="/play/2.html">第2集</a>
	<video src="/v/3.mp4"></video></body></html>`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte(page))
	}))
	defer srv.Close()

	res, err := FetchWithTrace(srv.URL+"/play/3.html", Options{Timeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Body) == 0 {
		t.Fatal("结果应回传页面 body 供剧集/剧名复用")
	}
	if res.FinalURL == "" {
		t.Fatal("结果应回传 finalURL 供相对链接绝对化")
	}
	if got := atomic.LoadInt32(&hits); got != 1 {
		t.Fatalf("解析只应抓一次页面，got %d 次", got)
	}
	// 从同一份 body 能提取出剧集与剧名，且不再产生新的网络请求。
	eps := ExtractEpisodes(string(res.Body), res.FinalURL)
	if len(eps) == 0 {
		t.Error("应能从复用的 body 提取剧集")
	}
	if title := ExtractPageTitle(string(res.Body)); title != "牧神记" {
		t.Errorf("应能从复用的 body 提取剧名「牧神记」，got %q", title)
	}
	if got := atomic.LoadInt32(&hits); got != 1 {
		t.Errorf("复用提取不应再抓页面，got %d 次", got)
	}
}
