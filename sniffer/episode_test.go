package sniffer

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestExtractEpisodesAnchors(t *testing.T) {
	page := `<div class="playlist">
		<a href="/play/1.html">第1集</a>
		<a href="/play/2.html">第 02 集</a>
		<a href="https://cdn.test/e3.mp4">第3集</a>
		<a href="/play/12.html">第十二集</a>
		<a href="/about.html">关于本站</a>
	</div>`
	got := ExtractEpisodes(page, "https://site.test/show/index.html")
	if len(got) != 4 {
		t.Fatalf("剧集数=%d, 期望 4: %+v", len(got), got)
	}
	// 按集数升序
	wantIdx := []int{1, 2, 3, 12}
	for i, e := range got {
		if e.Index != wantIdx[i] {
			t.Errorf("第%d项集数=%d, 期望 %d (%+v)", i, e.Index, wantIdx[i], e)
		}
	}
	// 绝对化
	if got[0].URL != "https://site.test/play/1.html" {
		t.Errorf("相对链接未绝对化: %s", got[0].URL)
	}
	// 直链识别
	if !got[2].IsDirect || got[2].Format != "mp4" {
		t.Errorf("mp4 直链未识别: %+v", got[2])
	}
	// 中文数字
	if got[3].Index != 12 {
		t.Errorf("「第十二集」解析错误: %+v", got[3])
	}
}

func TestExtractEpisodesEPAndJSON(t *testing.T) {
	page := `<script>
		var list = [
		  {title: "EP 1", url: "/v/1.m3u8"},
		  {name:"EP05", href:"/v/5.html"},
		  {"text":"第8话","src":"https://cdn.test/e8.mp4"}
		];
	</script>`
	got := ExtractEpisodes(page, "https://site.test/")
	if len(got) != 3 {
		t.Fatalf("剧集数=%d, 期望 3: %+v", len(got), got)
	}
	idx := map[int]Episode{}
	for _, e := range got {
		idx[e.Index] = e
	}
	if _, ok := idx[1]; !ok {
		t.Errorf("EP 1 未解析: %+v", got)
	}
	if _, ok := idx[5]; !ok {
		t.Errorf("EP05 未解析: %+v", got)
	}
	if e, ok := idx[8]; !ok || !e.IsDirect || e.Format != "mp4" {
		t.Errorf("第8话直链未解析: %+v", got)
	}
}

func TestExtractEpisodesDedupAndEmpty(t *testing.T) {
	page := `<a href="/p/1.html">第1集</a><a href="/p/1.html">第 1 集</a>
	         <a href="/p/2.html">第2集</a>`
	got := ExtractEpisodes(page, "https://site.test/")
	if len(got) != 2 {
		t.Fatalf("去重后应为 2 集, got %d: %+v", len(got), got)
	}
	none := ExtractEpisodes(`<a href="/a">首页</a><a href="/b">关于</a>`, "https://site.test/")
	if len(none) != 0 {
		t.Fatalf("无集数链接应返回空: %+v", none)
	}
}

func TestCnToInt(t *testing.T) {
	cases := map[string]int{
		"一": 1, "十": 10, "十二": 12, "二十": 20, "二十一": 21, "一百零八": 108,
	}
	for in, want := range cases {
		if got, ok := cnToInt(in); !ok || got != want {
			t.Errorf("cnToInt(%q)=%d,%v, want %d", in, got, ok, want)
		}
	}
}

func TestFetchEpisodesWithServer(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/show" {
			fmt.Fprint(w, `<a href="/play/1.html">第1集</a><a href="/play/2.html">第2集</a>`)
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()
	got, err := FetchEpisodes(srv.URL+"/show", Options{Timeout: 3 * time.Second})
	if err != nil {
		t.Fatalf("FetchEpisodes 失败: %v", err)
	}
	if len(got) != 2 || got[0].Index != 1 || got[1].Index != 2 {
		t.Fatalf("结果错误: %+v", got)
	}
}

// TestExtractEpisodesDominantLine 回归：maccms 真实站点形态——入口按钮
//（「立即播放」指向线路 2）排在剧集列表之前，推荐区混入其它动漫详情页；
// 期望：主导线路锁定（整张列表落在线路 3）、按钮被挤出去、跨线路同集数去重。
func TestExtractEpisodesDominantLine(t *testing.T) {
	page := `<a href="/play/2/1.html">立即播放</a>
<a href="/anime/1c18e3959c6f381579bea670.html">国语/1986国语/1986已完结</a>
<a href="/play/3/1.html">第01集</a><a href="/play/3/2.html">第02集</a><a href="/play/3/3.html">第03集</a><a href="/play/3/4.html">第04集</a>
<a href="/play/2/1.html">第01集</a><a href="/play/2/2.html">第02集</a><a href="/play/2/3.html">第03集</a><a href="/play/2/4.html">第04集</a>
<a href="/play/1/1.html">1集</a><a href="/play/1/2.html">2集</a>`
	got := ExtractEpisodes(page, "https://s.test/anime/abc123.html")
	if len(got) != 4 {
		t.Fatalf("episodes = %d, want 4:\n%+v", len(got), got)
	}
	line := ""
	for i, e := range got {
		if e.Index != i+1 {
			t.Errorf("ep%d index = %d", i+1, e.Index)
		}
		cur := lineOf(e.URL)
		if line == "" {
			line = cur
		} else if line != cur {
			t.Errorf("线路混杂: %q vs %q", line, cur)
		}
	}
	if strings.Contains(got[0].Title, "立即播放") {
		t.Errorf("入口按钮标题泄漏: %q", got[0].Title)
	}
}

// TestExtractEpisodesFallbackLine 主导线路缺集时回退其它线路：宁可跨线路
// 也不缺集。
func TestExtractEpisodesFallbackLine(t *testing.T) {
	page := `<a href="/play/3/1.html">第01集</a><a href="/play/3/2.html">第02集</a><a href="/play/3/3.html">第03集</a>
<a href="/play/2/1.html">第01集</a><a href="/play/2/2.html">第02集</a><a href="/play/2/3.html">第03集</a><a href="/play/2/4.html">第04集</a>`
	got := ExtractEpisodes(page, "https://s.test/anime/abc123.html")
	if len(got) != 4 {
		t.Fatalf("episodes = %d, want 4:\n%+v", len(got), got)
	}
	if got[0].Index != 1 || got[3].Index != 4 {
		t.Errorf("集数异常: %+v", got)
	}
}
