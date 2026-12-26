package main

// HLS 端到端测试：用本机 ffmpeg 生成测试视频 → 切成分片 m3u8 → 本地 HTTP 服务提供
// → 走 ResolveHLS + FetchHLS 并发下载与合并 → ffprobe 校验产物。

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/robertpanvip/vidpeek/sniffer"
)

func requireFFmpeg(t *testing.T) string {
	t.Helper()
	bin, err := ffmpegBin()
	if err != nil {
		t.Skipf("跳过 HLS e2e（无 ffmpeg）: %v", err)
	}
	return bin
}

func ffprobeBin(t *testing.T) string {
	t.Helper()
	if p, err := exec.LookPath("ffprobe"); err == nil {
		return p
	}
	return ""
}

// makeHLSSource 在 dir 下生成 src.mp4 + index.m3u8 + seg*.ts，返回 src.mp4 字节数。
func makeHLSSource(t *testing.T, bin, dir string) {
	t.Helper()
	run := func(args ...string) {
		t.Helper()
		cmd := exec.Command(bin, args...)
		cmd.Stdout = os.Stderr
		cmd.Stderr = os.Stderr
		if err := cmd.Run(); err != nil {
			t.Fatalf("ffmpeg 命令失败: %v (%v)", err, args)
		}
	}
	// 用 H.264（真实 HLS 几乎都是 h264/aac）：mpeg4-part2 在 TS→MP4 时
	// 会有 dimensions-not-set 问题，与被测代码无关。
	run("-hide_banner", "-loglevel", "error", "-y",
		"-f", "lavfi", "-i", "testsrc=duration=4:size=160x120:rate=10",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=4",
		"-c:v", "libopenh264", "-g", "10", "-keyint_min", "10", "-c:a", "aac", "-shortest",
		filepath.Join(dir, "src.mp4"))
	run("-hide_banner", "-loglevel", "error", "-y",
		"-i", filepath.Join(dir, "src.mp4"), "-c", "copy", "-f", "hls",
		"-hls_time", "1", "-hls_list_size", "0", "-hls_flags", "split_by_time",
		"-hls_segment_filename", filepath.Join(dir, "seg%03d.ts"),
		filepath.Join(dir, "index.m3u8"))
}

func TestResolveAndFetchHLS(t *testing.T) {
	bin := requireFFmpeg(t)
	srcDir := t.TempDir()
	makeHLSSource(t, bin, srcDir)

	srv := httptest.NewServer(http.FileServer(http.Dir(srcDir)))
	defer srv.Close()

	// 1) 解析 playlist
	res, err := ResolveHLS(srv.URL+"/index.m3u8", 5*time.Second)
	if err != nil {
		t.Fatalf("ResolveHLS 失败: %v", err)
	}
	if res.Playlist.IsMaster || len(res.Playlist.Segments) < 1 {
		t.Fatalf("应为 media 且含分片: %+v", res.Playlist)
	}
	t.Logf("HLS 分片数=%d, 加密=%v", len(res.Playlist.Segments), res.Playlist.IsEncrypted())

	// 2) 并发下载 + 合并
	dest := filepath.Join(t.TempDir(), "merged.mp4")
	var mu sync.Mutex
	var terminal, errMsg string
	done := make(chan struct{})
	FetchHLS(srv.URL+"/index.m3u8", dest, 8, func(p FetchProgress) {
		if p.State == "done" || p.State == "error" {
			mu.Lock()
			terminal = p.State
			errMsg = p.ErrMsg
			mu.Unlock()
			select {
			case <-done:
			default:
				close(done)
			}
		}
	})
	select {
	case <-done:
	case <-time.After(60 * time.Second):
		t.Fatal("HLS 合并超时")
	}
	mu.Lock()
	state, msg := terminal, errMsg
	mu.Unlock()
	if state != "done" {
		t.Fatalf("HLS 终态应为 done, got %s: %s", state, msg)
	}

	// 3) 校验产物：能被 ffprobe 识别为含视频流的文件
	st, err := os.Stat(dest)
	if err != nil || st.Size() == 0 {
		t.Fatalf("合并产物为空: %v", err)
	}
	if probe := ffprobeBin(t); probe != "" {
		out, err := exec.Command(probe, "-v", "error", "-select_streams", "v:0",
			"-show_entries", "stream=codec_name,width,height", "-of", "csv=p=0", dest).CombinedOutput()
		if err != nil || !strings.Contains(string(out), "160") {
			t.Fatalf("ffprobe 校验失败: err=%v out=%q", err, out)
		}
		t.Logf("合并产物 ffprobe: %s (%d bytes)", strings.TrimSpace(string(out)), st.Size())
	} else {
		t.Logf("合并产物 %d bytes（无 ffprobe，跳过流校验）", st.Size())
	}
}

// TestFetchHLSEncrypted 验证 AES-128 加密分片：下载 key、改写 playlist 的 KEY URI、ffmpeg 解密合并。
func TestFetchHLSEncrypted(t *testing.T) {
	bin := requireFFmpeg(t)
	srcDir := t.TempDir()
	makeHLSSource(t, bin, srcDir)

	// key 文件（16 字节 AES-128 key）。
	key := []byte("0123456789abcdef")
	if err := os.WriteFile(filepath.Join(srcDir, "key.bin"), key, 0o644); err != nil {
		t.Fatal(err)
	}
	// hls_key_info_file：第一行 key 路径，第二行 key URI（页面上可见的相对地址）。
	info := filepath.Join(srcDir, "key.info")
	// hls_key_info_file 格式：第一行 key URI（写进 m3u8 的相对地址），
	// 第二行实际 key 文件路径（ffmpeg 从这里读取字节）。
	keyPath := filepath.Join(srcDir, "key.bin")
	if err := os.WriteFile(info, []byte("key.bin\n"+keyPath+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(bin, "-hide_banner", "-loglevel", "error", "-y",
		"-i", filepath.Join(srcDir, "src.mp4"), "-c", "copy", "-f", "hls",
		"-hls_time", "1", "-hls_list_size", "0", "-hls_flags", "split_by_time",
		"-hls_key_info_file", info,
		"-hls_segment_filename", filepath.Join(srcDir, "e%03d.ts"),
		filepath.Join(srcDir, "enc.m3u8"))
	cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("生成加密 HLS 失败: %v", err)
	}

	srv := httptest.NewServer(http.FileServer(http.Dir(srcDir)))
	defer srv.Close()

	res, err := ResolveHLS(srv.URL+"/enc.m3u8", 5*time.Second)
	if err != nil {
		t.Fatalf("ResolveHLS 加密失败: %v", err)
	}
	if !res.Playlist.IsEncrypted() {
		t.Fatalf("应识别为加密: %s", res.MediaText)
	}

	dest := filepath.Join(t.TempDir(), "enc-merged.mp4")
	done := make(chan string, 1)
	FetchHLS(srv.URL+"/enc.m3u8", dest, 8, func(p FetchProgress) {
		if p.State == "done" || p.State == "error" {
			select {
			case done <- p.State + "|" + p.ErrMsg:
			default:
			}
		}
	})
	select {
	case r := <-done:
		if !strings.HasPrefix(r, "done") {
			t.Fatalf("加密 HLS 合并失败: %s", r)
		}
	case <-time.After(60 * time.Second):
		t.Fatal("加密 HLS 合并超时")
	}
	if probe := ffprobeBin(t); probe != "" {
		out, err := exec.Command(probe, "-v", "error", "-select_streams", "v:0",
			"-show_entries", "stream=codec_name", "-of", "csv=p=0", dest).CombinedOutput()
		if err != nil || !strings.Contains(string(out), "h264") {
			t.Fatalf("解密产物校验失败: %v %q", err, out)
		}
		t.Logf("加密 HLS 解密合并成功: %s", strings.TrimSpace(string(out)))
	}
}

func TestHlsDestFor(t *testing.T) {
	t.Setenv("GX_DOWNLOAD_DIR", t.TempDir())
	got := HlsDestFor("https://cdn.test/live/series/index.m3u8?token=abc")
	if !strings.HasSuffix(got, "index.mp4") {
		t.Fatalf("m3u8 应生成本地 mp4 路径: %s", got)
	}
	if strings.Contains(got, "?") || strings.Contains(got, "token") {
		t.Fatalf("路径不应含查询串: %s", got)
	}
	_ = fmt.Sprintf // 保持 fmt 引用（供日志扩展）
}

// 评审 P2 回归：分片扩展名不得把 query 串带进本地文件名（Windows 文件名
// 不允许 ? 等字符），且只接受媒体容器后缀白名单，其余一律回退 .ts。
func TestSafeSegmentExt(t *testing.T) {
	cases := []struct {
		url  string
		want string
	}{
		{"https://cdn.test/v/segment.ts", ".ts"},
		{"https://cdn.test/v/segment.ts?token=abc&expires=123", ".ts"},      // query 不得泄漏进文件名
		{"https://cdn.test/v/seg-001.m4s?Expires=x", ".m4s"},                // 白名单后缀
		{"https://cdn.test/v/video.mp4", ".mp4"},
		{"https://cdn.test/v/seg", ".ts"},                                   // 无后缀
		{"https://cdn.test/v/seg.php?id=1", ".ts"},                          // 非媒体后缀回退
		{"https://cdn.test/v/seg.TS?x=1", ".ts"},                            // 大小写归一
		{"!!!not-a-url", ".ts"},                                             // 解析失败回退
	}
	for _, c := range cases {
		if got := safeSegmentExt(c.url); got != c.want {
			t.Errorf("safeSegmentExt(%q) = %q, want %q", c.url, got, c.want)
		}
	}
}

// TestGlobalCookieReachesHLSPlaylist 验证全局 Cookie 贯通到 HLS playlist 请求：
// 服务器要求 Cookie，否则拒绝；ResolveHLS 应带上全局 Cookie 成功解析。
func TestGlobalCookieReachesHLSPlaylist(t *testing.T) {
	sniffer.ClearGlobalHeaders()
	defer sniffer.ClearGlobalHeaders()
	sniffer.SetCookie("hls=required")

	playlist := "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:4\n#EXTINF:4.0,\nseg0.ts\n#EXT-X-ENDLIST\n"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Cookie") != "hls=required" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		_, _ = w.Write([]byte(playlist))
	}))
	defer srv.Close()

	res, err := ResolveHLS(srv.URL+"/index.m3u8", 3*time.Second)
	if err != nil {
		t.Fatalf("ResolveHLS 未带全局 Cookie: %v", err)
	}
	if len(res.Playlist.Segments) != 1 || !strings.HasSuffix(res.Playlist.Segments[0].URI, "seg0.ts") {
		t.Fatalf("解析结果不符: %+v", res.Playlist)
	}
}
