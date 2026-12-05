package sniffer

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestExtractPageTitle(t *testing.T) {
	cases := []struct {
		name string
		html string
		want string
	}{
		{
			name: "omofuna 真实标题：剧名+集数+站点后缀",
			html: `<html><head><title>牧神记 50集-Omofun动漫</title></head></html>`,
			want: "牧神记",
		},
		{
			name: "竖线分隔站点后缀",
			html: `<title>第3集 | 牧神记 | 在线观看</title>`,
			want: "牧神记",
		},
		{
			name: "og:title 兜底（无 title 标签）",
			html: `<meta property="og:title" content="牧神记 第50集 - Omofun">`,
			want: "牧神记",
		},
		{
			name: "HTML 实体解码",
			html: `<title>牧神记&amp;番外 50集-站点</title>`,
			want: "牧神记&番外",
		},
		{
			name: "无集数后缀",
			html: `<title>牧神记-Omofun动漫</title>`,
			want: "牧神记",
		},
		{
			name: "ep 集数后缀",
			html: `<title>Movie EP 12 | Site</title>`,
			want: "Movie",
		},
		{
			name: "无标题",
			html: `<html><body>no title</body></html>`,
			want: "",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := ExtractPageTitle(c.html)
			if got != c.want {
				t.Fatalf("ExtractPageTitle = %q, want %q", got, c.want)
			}
		})
	}
}

func TestFetchTitle(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(`<html><head><title>牧神记 50集-Omofun动漫</title></head></html>`))
	}))
	defer srv.Close()

	got, err := FetchTitle(srv.URL, Options{Timeout: 3 * time.Second})
	if err != nil {
		t.Fatalf("FetchTitle: %v", err)
	}
	if got != "牧神记" {
		t.Fatalf("FetchTitle = %q, want 牧神记", got)
	}
}
