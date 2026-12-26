package main

// DASH 端到端：ffmpeg 生成 fmp4 分片 + MPD → 本地 HTTP → FetchDASH 并发下载合并 → ffprobe 校验。

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/robertpanvip/vidpeek/sniffer"
)

// makeDASPSource 生成 init.mp4 + seg*.m4s + manifest.mpd。
func makeDASPSource(t *testing.T, bin, dir string) {
	t.Helper()
	cmd := exec.Command(bin, "-hide_banner", "-loglevel", "error", "-y",
		"-f", "lavfi", "-i", "testsrc=duration=4:size=160x120:rate=10",
		"-c:v", "libopenh264", "-g", "10", "-keyint_min", "10",
		"-f", "dash", "-seg_duration", "2", "-use_template", "1", "-use_timeline", "0",
		"-init_seg_name", "init.mp4", "-media_seg_name", "seg-$Number%05d$.m4s",
		filepath.Join(dir, "manifest.mpd"))
	cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("ffmpeg 生成 DASH 失败: %v", err)
	}
}

func TestFetchDASHEndToEnd(t *testing.T) {
	bin := requireFFmpeg(t)
	dir := t.TempDir()
	makeDASPSource(t, bin, dir)

	// ffmpeg 生成的 MPD 用 SegmentTemplate；确认有 init 与分片文件。
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var segs int
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".m4s") {
			segs++
		}
	}
	if segs == 0 {
		t.Skip("ffmpeg 未生成 m4s 分片，跳过")
	}

	srv := httptest.NewServer(http.FileServer(http.Dir(dir)))
	defer srv.Close()

	dest := filepath.Join(dir, "out.mp4")
	done := make(chan string, 8)
	var lastErr string
	FetchDASH(srv.URL+"/manifest.mpd", dest, 4, func(p FetchProgress) {
		if p.ErrMsg != "" {
			lastErr = p.ErrMsg
		}
		if p.State == "done" || p.State == "error" {
			select {
			case done <- p.State:
			default:
			}
		}
	})
	select {
	case state := <-done:
		if state != "done" {
			t.Fatalf("FetchDASH 状态=%s err=%s", state, lastErr)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("FetchDASH 超时")
	}

	probe := ffprobeBin(t)
	if probe != "" {
		out, _ := exec.Command(probe, "-v", "error", "-show_entries", "format=duration", "-of", "default=nw=1", dest).CombinedOutput()
		if !strings.Contains(string(out), "=") {
			t.Fatalf("ffprobe 无法识别产物: %s", out)
		}
	}
	if st, _ := os.Stat(dest); st == nil || st.Size() == 0 {
		t.Fatal("产物为空")
	}
}

func TestFetchDASHGlobalCookie(t *testing.T) {
	sniffer.ClearGlobalHeaders()
	defer sniffer.ClearGlobalHeaders()
	sniffer.SetCookie("dash=required")

	mpd := `<MPD type="static" mediaPresentationDuration="PT4S"><Period><AdaptationSet mimeType="video/mp4">
	  <Representation id="1" bandwidth="1000"><BaseURL>v/</BaseURL>
	    <SegmentTemplate media="s-$Number$.m4s" initialization="init.mp4" startNumber="1" duration="2000" timescale="1000"/>
	  </Representation></AdaptationSet></Period></MPD>`
	// hit 由多个 HTTP handler goroutine 并发写：必须用原子量（-race 实锤修复）。
	var hit atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Cookie") != "dash=required" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		hit.Store(true)
		if strings.HasSuffix(r.URL.Path, ".mpd") {
			_, _ = fmt.Fprint(w, mpd)
			return
		}
		_, _ = w.Write([]byte("dummy"))
	}))
	defer srv.Close()

	dest := filepath.Join(t.TempDir(), "out.mp4")
	done := make(chan string, 8)
	FetchDASH(srv.URL+"/manifest.mpd", dest, 2, func(p FetchProgress) {
		if p.State == "done" || p.State == "error" {
			select {
			case done <- p.State:
			default:
			}
		}
	})
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("超时")
	}
	if !hit.Load() {
		t.Fatal("全局 Cookie 未贯通到 DASH 请求")
	}
}
