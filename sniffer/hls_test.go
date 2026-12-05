package sniffer

import "testing"

const masterPlaylist = `#EXTM3U
#EXT-X-VERSION:3
#EXT-X-STREAM-INF:BANDWIDTH=800000,RESOLUTION=640x360
low/index.m3u8
#EXT-X-STREAM-INF:BANDWIDTH=2400000,RESOLUTION=1280x720
high/index.m3u8
#EXT-X-STREAM-INF:BANDWIDTH=1200000,RESOLUTION=854x480
mid/index.m3u8
`

const mediaPlaylist = `#EXTM3U
#EXT-X-VERSION:3
#EXT-X-TARGETDURATION:10
#EXT-X-KEY:METHOD=AES-128,URI="key.bin",IV=0x1234
#EXTINF:10.0,
seg0.ts
#EXTINF:9.5,
https://cdn.test/seg1.ts
#EXT-X-ENDLIST
`

func TestParseHLSMaster(t *testing.T) {
	pl, err := ParseHLS(masterPlaylist, "https://site.test/live/master.m3u8")
	if err != nil {
		t.Fatalf("解析 master 失败: %v", err)
	}
	if !pl.IsMaster || len(pl.Variants) != 3 {
		t.Fatalf("应为 3 变体 master: %+v", pl)
	}
	if pl.Variants[0].URL != "https://site.test/live/low/index.m3u8" {
		t.Errorf("相对变体 URL 未绝对化: %s", pl.Variants[0].URL)
	}
	best, ok := pl.BestVariant()
	if !ok || best.Bandwidth != 2400000 || best.Width != 1280 {
		t.Fatalf("BestVariant 错误: %+v ok=%v", best, ok)
	}
}

func TestParseHLSMedia(t *testing.T) {
	pl, err := ParseHLS(mediaPlaylist, "https://site.test/live/high/index.m3u8")
	if err != nil {
		t.Fatalf("解析 media 失败: %v", err)
	}
	if pl.IsMaster || len(pl.Segments) != 2 {
		t.Fatalf("应为 2 分片 media: %+v", pl)
	}
	s0 := pl.Segments[0]
	if s0.URI != "https://site.test/live/high/seg0.ts" || s0.Duration != 10 {
		t.Errorf("分片0 解析错误: %+v", s0)
	}
	if s0.Key == nil || s0.Key.Method != "AES-128" || s0.Key.URI != "https://site.test/live/high/key.bin" || s0.Key.IV != "0x1234" {
		t.Errorf("AES-128 密钥解析错误: %+v", s0.Key)
	}
	s1 := pl.Segments[1]
	if s1.URI != "https://cdn.test/seg1.ts" || s1.Key == nil {
		t.Errorf("分片1 解析错误（应继承 key）: %+v", s1)
	}
	if !pl.IsEncrypted() {
		t.Error("应识别为加密")
	}
}

func TestParseHLSPlainMedia(t *testing.T) {
	pl, err := ParseHLS("#EXTM3U\n#EXTINF:4,\na.ts\n#EXTINF:4,\nb.ts\n", "https://site.test/v/")
	if err != nil {
		t.Fatal(err)
	}
	if len(pl.Segments) != 2 || pl.IsEncrypted() {
		t.Fatalf("明文 media 解析错误: %+v", pl)
	}
	if pl.Segments[0].URI != "https://site.test/v/a.ts" {
		t.Errorf("URI 错误: %s", pl.Segments[0].URI)
	}
}

func TestParseHLSEmpty(t *testing.T) {
	if _, err := ParseHLS("#EXTM3U\n", "https://site.test/x.m3u8"); err == nil {
		t.Fatal("空 playlist 应返回错误")
	}
}
