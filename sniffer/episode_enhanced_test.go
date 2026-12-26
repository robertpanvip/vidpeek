package sniffer

import (
	"testing"
)

func TestExtractEpisodesJSONLD(t *testing.T) {
	page := `<html><head><script type="application/ld+json">
	{
	  "@context": "https://schema.org",
	  "@type": "TVSeries",
	  "name": "牧神记",
	  "episode": [
	    {"@type":"Episode","name":"第1集","url":"/play/1.html"},
	    {"@type":"Episode","name":"第2集","url":"/play/2.html"},
	    {"@type":"Episode","episodeNumber":3,"url":"/play/3.html"}
	  ]
	}
	</script></head></html>`
	got := ExtractEpisodes(page, "https://site.test/anime/x/")
	if len(got) != 3 {
		t.Fatalf("JSON-LD 应提取 3 集, got %d: %+v", len(got), got)
	}
	for i, e := range got {
		if e.Index != i+1 {
			t.Fatalf("第%d集 index=%d, want %d", i+1, e.Index, i+1)
		}
	}
	if got[0].URL != "https://site.test/play/1.html" {
		t.Fatalf("URL 绝对化失败: %s", got[0].URL)
	}
}

func TestExtractEpisodesOgVideo(t *testing.T) {
	// og:video 指向直链，标题里带集数 → 应作为一集（直链可播）。
	page := `<html><head>
	<meta property="og:video" content="https://cdn.test/v/ep12.mp4">
	<meta property="og:title" content="牧神记 第12集">
	</head></html>`
	got := ExtractEpisodes(page, "https://site.test/play/12.html")
	if len(got) != 1 {
		t.Fatalf("og:video 应提取 1 集, got %+v", got)
	}
	if !got[0].IsDirect || got[0].Format != "mp4" || got[0].Index != 12 {
		t.Fatalf("og:video 条目不符: %+v", got[0])
	}
}

func TestExtractEpisodesInlinePlaylist(t *testing.T) {
	// 页面内嵌播放列表：数组里只有 URL，靠文件名里的集数推断。
	page := `<script>
	var playerConfig = {
	  "playlist": [
	    {"src": "/v/01.m3u8"},
	    {"src": "/v/02.m3u8"},
	    {"src": "/v/03.m3u8"}
	  ]
	};
	</script>`
	got := ExtractEpisodes(page, "https://site.test/watch/")
	if len(got) != 3 {
		t.Fatalf("内嵌播放列表应提取 3 集, got %d: %+v", len(got), got)
	}
	for i, e := range got {
		if e.Index != i+1 || !e.IsDirect || e.Format != "m3u8" {
			t.Fatalf("第%d集不符: %+v", i+1, e)
		}
	}
}

func TestExtractEpisodesMergedDedup(t *testing.T) {
	// 同一集同时出现在 <a> 和 JSON-LD，应去重不重复。
	page := `<html><body>
	<a href="/play/1.html">第1集</a>
	<script type="application/ld+json">{"@type":"TVSeries","episode":[{"name":"第1集","url":"/play/1.html"},{"name":"第2集","url":"/play/2.html"}]}</script>
	</body></html>`
	got := ExtractEpisodes(page, "https://site.test/")
	if len(got) != 2 {
		t.Fatalf("去重后应 2 集, got %d: %+v", len(got), got)
	}
}

// TestIndexFromURLRejectsHashID 回归：maccms 详情页用数字开头的哈希串当 id
// （如 omofuna /anime/1c18e3959c6f381579bea670.html），推荐区里每个这种链接
// 都被误判成「第1集」，585 条候选污染整张剧集列表。
func TestIndexFromURLRejectsHashID(t *testing.T) {
	cases := []struct {
		url  string
		want int
	}{
		{"https://s.test/anime/1c18e3959c6f381579bea670.html", 0}, // 哈希 id
		{"https://s.test/anime/2x4k/index.html", 0},               // 数字后跟字母
		{"https://s.test/anime/4d99d345ec44951e827d6ea1.html", 0}, // 哈希 id
		{"https://s.test/anime/4d99d345ec44951e827d6ea1/play/3/1.html", 1},
		{"https://s.test/anime/4d99d345ec44951e827d6ea1/play/3/114.html", 114},
		{"https://s.test/play/12.html", 12},
		{"https://s.test/ep12.html", 12},
		{"https://s.test/v/2024/07.mp4", 7}, // 纯数字路径段兜底
	}
	for _, c := range cases {
		if got := indexFromURL(c.url); got != c.want {
			t.Errorf("indexFromURL(%s) = %d, want %d", c.url, got, c.want)
		}
	}
}
