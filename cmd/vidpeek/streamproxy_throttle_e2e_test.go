package main

// 限速代理端到端验证：真实 mp4 → 限速 Range 源 → StartStreamProxy（起播预缓冲）
// → 真实 ffmpeg -re 经代理解码。测量帧到达间隔，证明预缓冲把卡顿挡在起播前。
//
// 这条链路就是 VidPeek 播放真实网络片源时走的路径（GX_DEMO_VIDEO 本地样片
// 绕过了它，无法复现用户报告的卡顿）。

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

// findFullFFmpeg 找支持 lavfi/testsrc 的完整版 ffmpeg（测试夹具，不入包）。
func findFullFFmpeg() string {
	if v := os.Getenv("GX_TEST_FFMPEG"); v != "" {
		return v
	}
	cands := []string{
		`/c/Users/Administrator/AppData/Local/Temp/ffmpeg-dl/bin/ffmpeg-9.1-essentials_build/bin/ffmpeg.exe`,
	}
	for _, c := range cands {
		if _, err := os.Stat(c); err == nil {
			return c
		}
	}
	if p, err := exec.LookPath("ffmpeg"); err == nil {
		return p
	}
	return ""
}

// TestThrottledProxyPlayback 用限速源走真实代理链路，验证：
//  1. 起播预缓冲后，ffmpeg 顺序读不再因未就绪块长时间阻塞；
//  2. 帧以接近源节奏均匀到达（无"一卡一卡"的大间隔）。
func TestThrottledProxyPlayback(t *testing.T) {
	ffmpeg := findFullFFmpeg()
	if ffmpeg == "" {
		t.Skip("无完整版 ffmpeg（需 lavfi/testsrc），跳过限速端到端测试")
	}
	// 生成 8s、640x480、25fps 的高码率 mp4，确保切成足够多块。
	// faststart 便于边下边播。
	const w, h = 640, 480
	dir := t.TempDir()
	videoPath := filepath.Join(dir, "src.mp4")
	gen := exec.Command(ffmpeg, "-y", "-v", "error",
		"-f", "lavfi", "-i", fmt.Sprintf("testsrc=size=%dx%d:rate=25:duration=8", w, h),
		"-c:v", "mpeg4", "-q:v", "2", "-pix_fmt", "yuv420p",
		"-movflags", "+faststart", videoPath)
	if out, err := gen.CombinedOutput(); err != nil {
		t.Skipf("生成测试视频失败（编码器缺失）: %v | %s", err, out)
	}
	data, err := os.ReadFile(videoPath)
	if err != nil {
		t.Fatal(err)
	}

	// 限速 1.2MB/s + 64KB 块：视频码率高、每块下载约 50ms，头部预取需时间，
	// 足以暴露"零水位起播撞块"问题，同时整片下载不至于太慢。
	const chunk = 64 << 10
	srv, reqs := throttledRangeServer(data, 1200<<10)
	defer srv.Close()

	rb, err := NewRangeBuffer(srv.URL, 6, WithChunkSize(chunk), WithLookahead(16))
	if err != nil {
		t.Fatalf("NewRangeBuffer: %v", err)
	}
	defer rb.Close()

	// 复现修复前的问题：未预热时 ReadyChunks 通常 < 4（头部还在下载）。
	readyBefore := rb.ReadyChunks()

	// 修复后：起播预缓冲等头部 4 块就绪。
	const warmWant = 4
	warm := rb.WaitWarm(warmWant, 12*time.Second)
	readyAfter := rb.ReadyChunks()
	if warm < warmWant {
		t.Fatalf("起播预缓冲未达标: warm=%d want=%d (视频块数有限?)", warm, warmWant)
	}
	t.Logf("预缓冲: 前=%d 块就绪 → 后=%d 块就绪, 并发请求=%d, 视频=%d字节",
		readyBefore, readyAfter, atomic.LoadInt32(reqs), len(data))

	px, err := NewStreamProxy(rb)
	if err != nil {
		t.Fatalf("NewStreamProxy: %v", err)
	}
	defer px.Close()

	// 真实 ffmpeg 经代理 -re 解码到 rawvideo null，逐帧读取测到达间隔。
	frameSize := w * h * 4
	cmd := exec.Command(ffmpeg, "-v", "error", "-nostdin", "-re", "-i", px.URL(),
		"-f", "rawvideo", "-pix_fmt", "rgba", "pipe:1")
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, frameSize)
	var gaps []time.Duration
	var last time.Time
	frames := 0
	for {
		filled := 0
		for filled < frameSize {
			n, e := stdout.Read(buf[filled:])
			if n > 0 {
				filled += n
			}
			if e != nil {
				break
			}
		}
		if filled < frameSize {
			break
		}
		now := time.Now()
		if !last.IsZero() {
			gaps = append(gaps, now.Sub(last))
		}
		last = now
		frames++
	}
	_ = cmd.Wait()
	if frames < 50 {
		t.Fatalf("解码帧数过少: %d", frames)
	}

	// 统计：25fps 正常帧间隔 ~40ms。允许抖动，但不应有 >500ms 的卡顿间隔。
	maxGap := time.Duration(0)
	longStalls := 0
	for _, g := range gaps {
		if g > maxGap {
			maxGap = g
		}
		if g > 500*time.Millisecond {
			longStalls++
		}
	}
	t.Logf("解码 %d 帧, 最大帧间隔=%v, >500ms 卡顿次数=%d", frames, maxGap, longStalls)
	if longStalls > 2 {
		t.Fatalf("限速下仍有明显卡顿: %d 次 >500ms (max=%v)", longStalls, maxGap)
	}
}

