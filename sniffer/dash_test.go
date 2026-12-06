package sniffer

import (
	"strings"
	"testing"
)

func TestParseMPDSegmentTemplate(t *testing.T) {
	mpd := `<?xml version="1.0"?>
	<MPD xmlns="urn:mpeg:dash:schema:mpd:2011" type="static" mediaPresentationDuration="PT30S">
	  <Period>
	    <AdaptationSet mimeType="video/mp4">
	      <Representation id="1" bandwidth="500000" width="640" height="360">
	        <BaseURL>v/</BaseURL>
	        <SegmentTemplate timescale="1000" duration="4000" startNumber="1" media="seg-$Number$.m4s" initialization="init.mp4"/>
	      </Representation>
	    </AdaptationSet>
	  </Period>
	</MPD>`
	got, err := ParseMPD(mpd, "https://cdn.test/dash/manifest.mpd")
	if err != nil {
		t.Fatalf("ParseMPD: %v", err)
	}
	if got.InitURL != "https://cdn.test/dash/v/init.mp4" {
		t.Fatalf("InitURL=%q", got.InitURL)
	}
	if len(got.Segments) != 8 {
		t.Fatalf("分段数=%d, want 8 (30s/4s 向上取整), segs=%v", len(got.Segments), got.Segments)
	}
	if got.Segments[0] != "https://cdn.test/dash/v/seg-1.m4s" ||
		got.Segments[7] != "https://cdn.test/dash/v/seg-8.m4s" {
		t.Fatalf("分片 URL 不符: first=%q last=%q", got.Segments[0], got.Segments[7])
	}
}

func TestParseMPDSegmentList(t *testing.T) {
	mpd := `<MPD type="static">
	  <Period><AdaptationSet mimeType="video/mp4">
	    <Representation id="v1" bandwidth="2000000">
	      <BaseURL>https://cdn.test/v/</BaseURL>
	      <SegmentList duration="4">
	        <Initialization sourceURL="init.mp4"/>
	        <SegmentURL media="a1.m4s"/><SegmentURL media="a2.m4s"/>
	      </SegmentList>
	    </Representation>
	  </AdaptationSet></Period>
	</MPD>`
	got, err := ParseMPD(mpd, "https://cdn.test/m.mpd")
	if err != nil {
		t.Fatalf("ParseMPD: %v", err)
	}
	if got.InitURL != "https://cdn.test/v/init.mp4" {
		t.Fatalf("InitURL=%q", got.InitURL)
	}
	if len(got.Segments) != 2 || got.Segments[0] != "https://cdn.test/v/a1.m4s" {
		t.Fatalf("Segments=%v", got.Segments)
	}
}

func TestParseMPDChoicesHighestBandwidth(t *testing.T) {
	mpd := `<MPD type="static">
	  <Period><AdaptationSet mimeType="video/mp4">
	    <Representation id="low" bandwidth="400000"><BaseURL>low/</BaseURL>
	      <SegmentTemplate media="s-$Number$.m4s" startNumber="1" duration="4000" timescale="1000"/>
	    </Representation>
	    <Representation id="high" bandwidth="4000000"><BaseURL>high/</BaseURL>
	      <SegmentTemplate media="h-$Number$.m4s" startNumber="1" duration="4000" timescale="1000"/>
	    </Representation>
	  </AdaptationSet></Period>
	</MPD>`
	// 无 mediaPresentationDuration 时，用一个足够大的默认分片数；这里只验证选了 high。
	got, err := ParseMPD(mpd, "https://cdn.test/m.mpd")
	if err != nil {
		t.Fatalf("ParseMPD: %v", err)
	}
	if len(got.Segments) == 0 || !strings.Contains(got.Segments[0], "/high/") {
		t.Fatalf("应选最高码率 high，实际=%v", got.Segments)
	}
}

func TestParseMPDInvalid(t *testing.T) {
	if _, err := ParseMPD("not xml", "https://x/m.mpd"); err == nil {
		t.Fatal("非法 MPD 应返回错误")
	}
}

func TestExtractMPDDirect(t *testing.T) {
	e, ok := ExtractDirect("https://cdn.test/movie/manifest.mpd")
	if !ok || e.Format != "mpd" {
		t.Fatalf("mpd 直链识别失败: %+v ok=%v", e, ok)
	}
}
