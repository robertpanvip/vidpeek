package main

// 真实视频的端到端验证：ffmpeg 生成合法 mp4 → 静态 Range 服务器（模拟远端源）
// → 多段缓冲代理 → ffprobe 探测 + ffmpeg 解码出帧。
//
// 这条链路正是 VidPeek 播放时走的路径：Rust 后端把 <video src> 指向本地代理，
// ffmpeg 通过它读到的是多段并行预取的字节。用真实视频而非随机字节，才能证明
// "多段缓冲代理能让播放器真正出画"。

import (
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestStreamProxyRealVideo(t *testing.T) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("系统无 ffmpeg，跳过真实视频端到端测试")
	}
	ffprobe, err := exec.LookPath("ffprobe")
	if err != nil {
		t.Skip("系统无 ffprobe，跳过真实视频端到端测试")
	}

	// 1) 生成一个 3 秒、320x240、25fps 的合法 mp4（带 faststart）。
	// 编码器自动探测：优先 libx264，其次 libopenh264/mpeg4，避免环境差异。
	codec := pickTestEncoder(ffmpeg)
	dir := t.TempDir()
	videoPath := filepath.Join(dir, "src.mp4")
	gen := exec.Command(ffmpeg, "-y", "-v", "error",
		"-f", "lavfi", "-i", "testsrc=size=320x240:rate=25:duration=3",
		"-c:v", codec, "-pix_fmt", "yuv420p", "-movflags", "+faststart", videoPath)
	if out, err := gen.CombinedOutput(); err != nil {
		t.Fatalf("生成测试视频失败: %v | %s", err, out)
	}

	// 2) 静态文件服务器：Go 的 FileServer 原生支持 Range，模拟真实 CDN 源。
	fileSrv := httptest.NewServer(http.FileServer(http.Dir(dir)))
	defer fileSrv.Close()
	remoteURL := fileSrv.URL + "/src.mp4"

	// 3) 多段缓冲 + 本地代理（小 chunk 让多段并发在短片上也发生）。
	rb, err := NewRangeBuffer(remoteURL, 8, WithChunkSize(32<<10), WithLookahead(8))
	if err != nil {
		t.Fatalf("NewRangeBuffer: %v", err)
	}
	if rb.NoRange() {
		t.Fatal("静态服务器应支持 Range")
	}
	px, err := NewStreamProxy(rb)
	if err != nil {
		t.Fatalf("NewStreamProxy: %v", err)
	}
	defer px.Close()

	// 4) ffprobe 通过代理读元信息：应能拿到 320x240 与约 3 秒时长。
	probe := exec.Command(ffprobe, "-v", "error",
		"-show_entries", "stream=width,height:format=duration",
		"-of", "default=nw=1", px.URL())
	pout, err := probe.CombinedOutput()
	if err != nil {
		t.Fatalf("ffprobe 经代理探测失败: %v | %s", err, pout)
	}
	meta := string(pout)
	if !strings.Contains(meta, "width=320") || !strings.Contains(meta, "height=240") {
		t.Fatalf("代理视频尺寸不对: %s", meta)
	}
	if !strings.Contains(meta, "duration=") {
		t.Fatalf("代理视频无时长: %s", meta)
	}
	if d := probeDuration(meta); d < 2.5 || d > 3.5 {
		t.Fatalf("代理视频时长异常: %.2f (%s)", d, meta)
	}

	// 5) ffmpeg 经代理真正解码出帧（null muxer 不落盘，只验证能解）。
	decode := exec.Command(ffmpeg, "-v", "error", "-i", px.URL(),
		"-f", "null", "-")
	dout, err := decode.CombinedOutput()
	if err != nil {
		t.Fatalf("ffmpeg 经代理解码失败: %v | %s", err, dout)
	}

	// 6) 验证确实发生了多段并行请求（FileServer 不计，用独立计数服务器另测；
	//    这里至少确认缓冲已增长到能覆盖首段，证明预取生效）。
	if rb.Buffered() <= 0 {
		t.Fatal("多段缓冲未下载任何数据")
	}
}

// pickTestEncoder 探测可用编码器，优先 h264 系，退化到 mpeg4。
func pickTestEncoder(ffmpeg string) string {
	for _, c := range []string{"libx264", "libopenh264", "mpeg4"} {
		out, err := exec.Command(ffmpeg, "-hide_banner", "-encoders").CombinedOutput()
		if err == nil && strings.Contains(string(out), c) {
			return c
		}
	}
	return "mpeg4"
}

// probeDuration 从 "duration=3.000000" 行取秒数。
func probeDuration(meta string) float64 {
	for _, line := range strings.Split(meta, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "duration=") {
			v, _ := strconv.ParseFloat(strings.TrimPrefix(line, "duration="), 64)
			return v
		}
	}
	return 0
}

// 确保 os 包被使用（TempDir 之外，防御性预留给未来扩展）。
var _ = os.ErrNotExist
