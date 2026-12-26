package main

// 稳定性测试基线（评审建议）：连续切集、慢 CDN 起播看门狗、随机 Seek、
// 取消下载、关闭窗口清理、长时间播放（有界 soak）。
// 每类场景一个可复现的本地回归用例，全部走 httptest 本地服务，秒级完成。
//
// 取消下载（TestFetchHLSCanceledContext）与随机 Seek
// （TestRangeBufferConcurrentRandomReads / TestRangeBufferReadAllAndSeek）
// 已有专项，本文件补齐其余场景。

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/robertpanvip/gox-core/runtime/signal"
	"github.com/robertpanvip/vidpeek/sniffer"
)

// queueUIPoster 队列化 UI 投递器：signal.safe 的回调只入队，由 drainUntil 在
// 测试主 goroutine 统一执行。生产环境所有 signal 写都经 UI 线程串行派发，
// 测试若用 SyncPoster（回调在后台 goroutine 内联执行）会与主 goroutine 直读
// getter 形成并发写读——-race 报警是测试模型不真实，不是产品缺陷。
// 此处忠实模拟 UI 单线程模型：写只发生在执行回调的主 goroutine 上。
func queueUIPoster(t *testing.T) (drainUntil func(cond func() bool, d time.Duration), restore func()) {
	t.Helper()
	q := make(chan func(), 256)
	old := signal.SetUIPost(func(fn func()) bool {
		q <- fn
		return true
	})
	drainUntil = func(cond func() bool, d time.Duration) {
		deadline := time.Now().Add(d)
		for !cond() && time.Now().Before(deadline) {
			select {
			case fn := <-q:
				fn()
			default:
				time.Sleep(2 * time.Millisecond)
			}
		}
		for { // 清空残余回调，避免泄漏到下一个测试
			select {
			case fn := <-q:
				fn()
			default:
				return
			}
		}
	}
	restore = func() { signal.SetUIPost(old) }
	return
}

// ---- 1. 连续切集：令牌竞态 ----

func TestStabilityRapidSwitchStaleTokenIgnored(t *testing.T) {
	// 场景：用户点第 1 集（解析慢）→ 立刻点第 2 集（令牌更新）。
	// 第 1 集的起播回投迟到时必须被令牌校验拦下，不得覆盖第 2 集。
	drainUntil, restore := queueUIPoster(t)
	defer restore()

	videoSrc("") // 复位：确认被测路径没有写入
	tok1 := beginPlayback()
	tok2 := beginPlayback() // 第二次切集：tok1 全链路作废

	// 迟到的旧集起播（m3u8 直链路径，绕过代理直接进回投）。
	startPlaybackWithToken(tok1, "http://stale.example/v.m3u8", "m3u8", 2)
	drainUntil(func() bool { return false }, 150*time.Millisecond)
	if videoSrc() != "" {
		t.Fatalf("过期令牌的起播回投覆盖了当前会话: videoSrc=%q", videoSrc())
	}

	// 当前会话正常起播：回投必须生效。
	startPlaybackWithToken(tok2, "http://live.example/v.m3u8", "m3u8", 2)
	drainUntil(func() bool { return videoSrc() == "http://live.example/v.m3u8" }, 2*time.Second)
	if videoSrc() != "http://live.example/v.m3u8" {
		t.Fatalf("当前会话起播回投丢失: videoSrc=%q", videoSrc())
	}
}

// ---- 1b. 连续切集：真实慢解析/快解析乱序（评审建议补的端到端场景） ----

func TestStabilityRealSlowFastEpisodeParse(t *testing.T) {
	drainUntil, restore := queueUIPoster(t)
	defer restore()

	// 集 A 的页面 900ms 后才响应（慢解析），集 B 立即响应（快解析），
	// 真实走 SelectEpisodeAsync → ParsePage 完整解析链——不是直接构造令牌。
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "slow") {
			time.Sleep(900 * time.Millisecond)
		}
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte(
			`<html><body><video src="https://cdn.example` + r.URL.Path + `.m3u8"></video></body></html>`))
	}))
	defer srv.Close()

	SelectEpisodeAsync(sniffer.Episode{URL: srv.URL + "/slow-a", Title: "慢集A"}, 0)
	time.Sleep(80 * time.Millisecond) // A 先启动、正在慢解析
	SelectEpisodeAsync(sniffer.Episode{URL: srv.URL + "/fast-b", Title: "快集B"}, 1)

	// B 快速完成并起播：selectedURL / videoSrc 应为 B 的视频源。
	const bURL = "https://cdn.example/fast-b.m3u8"
	drainUntil(func() bool { return videoSrc() == bURL }, 3*time.Second)
	if selectedURL() != bURL {
		t.Fatalf("快集 B 应先完成解析: selectedURL=%q", selectedURL())
	}
	if videoSrc() != bURL {
		t.Fatalf("快集 B 应先起播: videoSrc=%q", videoSrc())
	}

	// A 的慢解析迟到完成：不得覆盖 B（令牌校验在解析完成后的回投处拦截）。
	drainUntil(func() bool { return false }, 1500*time.Millisecond) // 等 A 真正跑完
	if selectedURL() != bURL || videoSrc() != bURL {
		t.Fatalf("慢集 A 迟到结果覆盖了快集 B: selectedURL=%q videoSrc=%q", selectedURL(), videoSrc())
	}
}



// ---- 2. 慢 CDN：起播看门狗 ----

func TestStabilityPlayWatchdogSlowCDN(t *testing.T) {
	drainUntil, restore := queueUIPoster(t)
	defer restore()
	old := playWatchdogMs
	playWatchdogMs = 50 * time.Millisecond
	defer func() { playWatchdogMs = old }()

	videoErr("")
	// 场景 A：45s 阈值改为 50ms，下载进度 10s 内有更新（数据在流动）
	// → 看门狗不得误报「播放失败」。
	markPlayStart()
	gLastFetchProgressNano.Store(time.Now().UnixNano())
	time.Sleep(80 * time.Millisecond)
	checkPlayWatchdog(true, 0)
	drainUntil(func() bool { return false }, 30*time.Millisecond)
	if videoErr() != "" {
		t.Fatalf("下载进度推进中看门狗误报: %q", videoErr())
	}

	// 场景 B：进度停更超过 10s、始终无 duration → 必须报警给用户反馈。
	gLastFetchProgressNano.Store(time.Now().Add(-11 * time.Second).UnixNano())
	checkPlayWatchdog(true, 0)
	drainUntil(func() bool { return videoErr() != "" }, 1*time.Second)
	if videoErr() == "" {
		t.Fatal("进度停更且无出帧时看门狗必须报警")
	}

	// 场景 C：一旦出帧（duration > 0）永远不报警。
	videoErr("")
	markPlayStart()
	gLastFetchProgressNano.Store(0)
	time.Sleep(80 * time.Millisecond)
	checkPlayWatchdog(true, 1.0)
	drainUntil(func() bool { return false }, 30*time.Millisecond)
	if videoErr() != "" {
		t.Fatalf("已出帧仍报警: %q", videoErr())
	}
}

// ---- 3. 关闭窗口：关闭代理/缓冲要立刻解除在途读 ----

func TestStabilityCloseUnblocksInflightRead(t *testing.T) {
	// 慢源：每块 300ms，模拟播放中直接关窗（CloseStreamProxy → buffer.Close）。
	data := testData(2 << 20)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start, end, ok := parseReqRange(r.Header.Get("Range"), int64(len(data)))
		if !ok {
			http.Error(w, "bad range", http.StatusRequestedRangeNotSatisfiable)
			return
		}
		time.Sleep(300 * time.Millisecond)
		w.Header().Set("Accept-Ranges", "bytes")
		w.Header().Set("Content-Range", "bytes "+strconv.FormatInt(start, 10)+"-"+strconv.FormatInt(end, 10)+"/"+strconv.Itoa(len(data)))
		w.Header().Set("Content-Length", strconv.FormatInt(end-start+1, 10))
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(data[start : end+1])
	}))
	defer srv.Close()

	rb, err := NewRangeBuffer(srv.URL, 1, WithChunkSize(64<<10))
	if err != nil {
		t.Fatal(err)
	}

	type res struct {
		n   int
		err error
	}
	done := make(chan res, 1)
	go func() {
		n, e := rb.ReadAt(make([]byte, 2<<20), 0) // 大范围读，必然跨多个慢块
		done <- res{n, e}
	}()
	time.Sleep(200 * time.Millisecond) // 让读进入等待状态
	rb.Close()

	select {
	case r := <-done:
		if r.err != io.EOF && r.err != nil {
			t.Fatalf("关闭后应返回 EOF/nil，got %v", r.err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Close 后在途 ReadAt 未被解除阻塞（关窗卡死路径）")
	}
}

// ---- 4. 长时间播放：有界 soak（顺序读穿 16MB + 预取窗口滚动） ----

func TestStabilityLongPlaySoak(t *testing.T) {
	data := testData(16 << 20)
	srv := newRangeServer(t, data, true)
	defer srv.Close()

	rb, err := NewRangeBuffer(srv.URL, 4,
		WithChunkSize(256<<10), WithLookahead(4), WithKeepBehind(2))
	if err != nil {
		t.Fatal(err)
	}
	defer rb.Close()

	// 模拟长时间顺序播放：64KB/次读穿全量（相当于 1080p 码率下 ~1 分钟），
	// 期间预取窗口持续滚动、淘汰持续发生——长时间播放的内存稳定性即在此验证。
	buf := make([]byte, 64<<10)
	pos := 0
	for pos < len(data) {
		n, rerr := rb.ReadAt(buf, int64(pos))
		if rerr != nil && rerr != io.EOF {
			t.Fatalf("soak ReadAt@%d: %v", pos, rerr)
		}
		if n == 0 {
			t.Fatalf("soak ReadAt@%d 断流", pos)
		}
		for i := 0; i < n; i += 4096 {
			if buf[i] != data[pos+i] {
				t.Fatalf("soak @%d 数据不一致", pos+i)
			}
		}
		pos += n
	}
	if mem := rb.MemCached(); mem > 8<<20 {
		t.Errorf("soak 结束后常驻内存应有界: mem=%d（>8MB 说明窗口外未淘汰）", mem)
	}
	if rb.EvictedChunks() == 0 {
		t.Error("16MB 内容 + 6 块窗口：soak 结束应有淘汰记录")
	}
}

// ---- 6. 代理生命周期：旧请求不得关闭新请求的代理（评审 P1） ----

// TestStartProxyForStaleRequestDoesNotCloseNewProxy 回归：旧播放请求（token 已被
// beginPlayback 作废、goroutine 迟到进入 startProxyFor）不得在锁内无条件关闭
// 当前代理——那可能正是新请求刚注册、videoSrc 已指向的代理，关掉即黑屏。
// 修复语义：startProxyFor 入口先校验令牌，过期请求直接返回 errPlaySuperseded，
// 不触碰 activeProxy。
func TestStartProxyForStaleRequestDoesNotCloseNewProxy(t *testing.T) {
	data := testData(1 << 20) // 1MB，Range 模式，起播水位很快满足
	srv := newRangeServer(t, data, true)
	defer srv.Close()

	defer CloseStreamProxy()
	CloseStreamProxy() // 复位：确保干净起点

	// 新请求：token2 建立并注册代理（真实 RangeBuffer + StreamProxy，无需 ffmpeg）。
	tok2 := beginPlayback()
	url2, err := startProxyFor(tok2, srv.URL+"/v.mp4", 2)
	if err != nil {
		t.Fatalf("新请求建立代理失败: %v", err)
	}

	// 代理注册状态必须就位。
	proxyMu.Lock()
	reg := activeProxy
	proxyMu.Unlock()
	if reg == nil {
		t.Fatal("新请求的代理应已注册")
	}

	// 旧请求（token1 < token2）迟到进入 startProxyFor：
	// 修复后必须立刻返回 errPlaySuperseded，且不得关闭 token2 的代理。
	tok1 := tok2 - 1
	_, err = startProxyFor(tok1, srv.URL+"/old.mp4", 2)
	if err == nil {
		t.Fatal("过期令牌的 startProxyFor 应返回 errPlaySuperseded")
	}
	if !strings.Contains(err.Error(), "取代") {
		t.Fatalf("过期令牌应返回取代错误而非其他: %v", err)
	}

	// 关键断言：新代理仍然活着——videoSrc 指向的 URL 必须还能取到数据。
	proxyMu.Lock()
	reg2 := activeProxy
	proxyMu.Unlock()
	if reg2 == nil {
		t.Fatal("过期请求不得清空新请求已注册的代理")
	}
	if reg2.URL() != url2 {
		t.Fatalf("注册代理被替换: %s != %s", reg2.URL(), url2)
	}
	resp, rerr := http.Get(url2)
	if rerr != nil {
		t.Fatalf("过期请求关闭了新代理：URL 不可达: %v", rerr)
	}
	defer resp.Body.Close()
	got, _ := io.ReadAll(resp.Body)
	if len(got) == 0 {
		t.Fatal("新代理应能继续提供数据（读到 0 字节）")
	}

	// 对照组：当前会话自己再来一次（正常替换路径）应成功——确认不是把
	// 入口校验收得太死导致新请求也进不去。
	tok3 := beginPlayback()
	url3, err := startProxyFor(tok3, srv.URL+"/v.mp4", 2)
	if err != nil {
		t.Fatalf("当前会话建立代理失败: %v", err)
	}
	if url3 == "" {
		t.Fatal("当前会话代理 URL 为空")
	}
}
