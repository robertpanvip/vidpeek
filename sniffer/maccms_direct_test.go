package sniffer

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestUnescapePercentUnicode(t *testing.T) {
	// 苹果CMS 用 %uXXXX 编中文路径、%xx 编 ASCII，两者混在同一 URL 里。
	got := unescapePercent("%68%74%74%70%73%3A%2F%2F%76%2E%66%65%6E%67%62%61%6F%38%2E%63%6F%6D%2F%76%69%64%65%6F%2F%6D%75%73%68%65%6E%6A%69%2F%u7B2C%30%31%u96C6%2F%69%6E%64%65%78%2E%6D%33%75%38")
	want := "https://v.fengbao8.com/video/mushenji/第01集/index.m3u8"
	if got != want {
		t.Errorf("unescapePercent = %q, want %q", got, want)
	}
}

func TestResolveMaccmsDirectM3U8(t *testing.T) {
	// player_aaaa.url 解码后已是完整直链时，不该再走第三方播放器 AES 链路。
	body := `<script>var player_aaaa={"flag":"play","url":"%68%74%74%70%73%3A%2F%2F%76%2E%66%65%6E%67%62%61%6F%38%2E%63%6F%6D%2F%76%69%64%65%6F%2F%6D%75%73%68%65%6E%6A%69%2F%u7B2C%30%31%u96C6%2F%69%6E%64%65%78%2E%6D%33%75%38","from":"bfzym3u8","id":"x","sid":2,"nid":1,"vod_data":{"vod_name":"牧神记"}};</script>`
	entries := ResolveMaccms("https://www.omofuna.com/anime/x/play/2/1.html", []byte(body), Options{Timeout: time.Second})
	if len(entries) != 1 {
		t.Fatalf("应命中 1 条直链，实际 %d", len(entries))
	}
	if !strings.HasSuffix(entries[0].URL, "第01集/index.m3u8") {
		t.Errorf("URL = %q", entries[0].URL)
	}
	if entries[0].Format != "m3u8" {
		t.Errorf("Format = %q, want m3u8", entries[0].Format)
	}
	if entries[0].Label != "牧神记" {
		t.Errorf("Label = %q, want 牧神记", entries[0].Label)
	}
}

func TestFetchWithTraceDetailPageFollowsFirstEpisode(t *testing.T) {
	// 详情页只有剧集链接，第一集播放页才有 player_aaaa；应自动跟进并命中。
	playBody := `<script>var player_aaaa={"url":"%68%74%74%70%73%3A%2F%2F%63%64%6E%2E%74%65%73%74%2F%76%6F%64%2F%u7B2C%30%31%u96C6%2F%69%6E%64%65%78%2E%6D%33%75%38","from":"mp4","vod_data":{"vod_name":"测试剧"}};</script>`
	detailBody := `<a href="play/2/1.html">第01集</a><a href="play/2/2.html">第02集</a>`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/play/") {
			_, _ = w.Write([]byte(playBody))
			return
		}
		_, _ = w.Write([]byte(detailBody))
	}))
	defer srv.Close()

	res, err := FetchWithTrace(srv.URL+"/anime/x.html", Options{Timeout: 2 * time.Second, Client: srv.Client(), Browser: false})
	if err != nil {
		t.Fatalf("err: %v", err)
	}
	if res.Resolver != "maccms" {
		t.Errorf("Resolver = %q, want maccms; steps=%+v", res.Resolver, res.Steps)
	}
	if len(res.Entries) != 1 || !strings.Contains(res.Entries[0].URL, "第01集/index.m3u8") {
		t.Errorf("entries = %+v", res.Entries)
	}
}
