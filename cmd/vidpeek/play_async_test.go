package main

// 回归测试：doPlay 首次播放必须异步建代理，绝不在 UI 线程同步 WaitWarm。
// 旧逻辑在 onClick（UI 线程同步派发）里同步调 StartStreamProxy → WaitWarm(10,12s)，
// 慢源上最长卡住界面 12 秒，表现为「点了播放没画面」。修复后 StartPlayAsync
// 立即返回，缓冲就绪再回投 videoSrc。

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/robertpanvip/gox-core/runtime/signal"
)

// slowRangeServer 提供一个支持 Range、但每个请求都延迟的 mp4 源，模拟慢 CDN。
// 首块探测(HEAD)立即回，Range 数据块延迟 delay，保证 WaitWarm 一定耗时。
func slowRangeServer(size int64, delay time.Duration) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Accept-Ranges", "bytes")
		w.Header().Set("Content-Type", "video/mp4")
		if r.Method == http.MethodHead {
			w.Header().Set("Content-Length", strconv.FormatInt(size, 10))
			w.WriteHeader(http.StatusOK)
			return
		}
		time.Sleep(delay)
		// 忽略 Range：探测 bytes=0-0 也回 200，probe 走 content-length 降级。
		w.Header().Set("Content-Length", strconv.FormatInt(size, 10))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(make([]byte, size))
	}))
}

func TestStartPlayAsyncReturnsImmediately(t *testing.T) {
	// 慢源：每块 400ms，配合首块 128KB + 常规 1MB，WaitWarm 明显耗时。
	srv := slowRangeServer(8<<20, 400*time.Millisecond)
	defer srv.Close()

	// 测试环境没有 App UI runtime，signal.Safe 默认拒绝执行；注入同步投递器
	// 让后台回投的闭包立即兑现（真实 app 里由 UI 事件循环兑现）。
	old := signal.SetUIPost(signal.SyncPoster)
	defer signal.SetUIPost(old)

	// 复位信号，避免测试间串扰。
	videoSrc("")
	playing(false)
	defer CloseStreamProxy()

	start := time.Now()
	StartPlayAsync(srv.URL, "mp4", 4)
	elapsed := time.Since(start)

	// 关键断言：调用必须立即返回（远小于单次 WaitWarm 延迟）。
	// 若退回同步实现，这里会 >= 数秒。
	if elapsed > 150*time.Millisecond {
		t.Fatalf("StartPlayAsync 阻塞了 UI 线程: 耗时 %v（应 < 150ms）", elapsed)
	}
	// playing 由调用方 doPlay 立即设置；这里只验证 StartPlayAsync 不阻塞。
	// 后台就绪后 videoSrc 应被回投（给足超时）。
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		if videoSrc() != "" {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if videoSrc() == "" {
		t.Fatalf("后台未回投 videoSrc")
	}
}
