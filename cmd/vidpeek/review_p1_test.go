package main

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/robertpanvip/gox-core/runtime/signal"
	"github.com/robertpanvip/vidpeek/sniffer"
)

// 工程评审 P1 修复回归测试：
//  1. RangeBuffer 内存回收（播放窗口外淘汰，seek 回退重下载）
//  2. 播放会话竞态（beginPlayback/startProxyFor 令牌，旧请求作废）
//  3. ParseAsync Watchdog 生命周期（成功后不误报超时）
//  4. Cookie 按域隔离（ScopedHeadersFor）
//  5. HLS 统一取消（ctx 取消 → canceled）

// ---- 1. RangeBuffer 内存回收 ----

func TestRangeBufferEvictsFarChunks(t *testing.T) {
	const chunk = int64(1 << 20)
	data := testData(8 * int(chunk))
	srv := newRangeServer(t, data, true)
	defer srv.Close()

	buf, err := NewRangeBuffer(srv.URL, 2,
		WithChunkSize(chunk), WithLookahead(2), WithKeepBehind(2))
	if err != nil {
		t.Fatal(err)
	}
	defer buf.Close()

	read := func(off int64, n int) []byte {
		p := make([]byte, n)
		m, rerr := buf.ReadAt(p, off)
		if rerr != nil && rerr != io.EOF {
			t.Fatalf("ReadAt(%d): %v", off, rerr)
		}
		return p[:m]
	}

	// 播放推进到第 7 块前，先把头部块读热（ReadAt 内部会等待就绪），
	// 再跳到第 7 块：窗口 [5..9] 之外的就绪块应被淘汰。
	_ = read(0, int(chunk))
	_ = read(chunk, int(chunk))
	_ = read(2*chunk, int(chunk))
	far := read(6*chunk, int(chunk))
	if string(far) != string(data[6*chunk:7*chunk]) {
		t.Fatal("远端数据不匹配")
	}

	// 等淘汰生效（evictFar 在 ReadAt 里同步执行，无需等待）。
	if buf.EvictedChunks() == 0 {
		t.Error("播放推进后应淘汰窗口外的就绪块")
	}
	mem := buf.MemCached()
	total := int64(len(data))
	if mem >= total {
		t.Errorf("淘汰后常驻内存应小于总大小: mem=%d total=%d", mem, total)
	}
	// 8MB 内容、窗口 [4..9]：常驻应远小于总量（≥2 块被淘汰）。
	if mem > total-int64(2)*chunk {
		t.Errorf("至少应淘汰 2 块: mem=%d", mem)
	}

	// seek 回退：被淘汰的块应自动重新下载且数据正确。
	head := read(0, int(chunk))
	if string(head) != string(data[:chunk]) {
		t.Fatal("seek 回退后头部数据不匹配（淘汰-重下载路径坏了）")
	}
}

// ---- 2. 播放会话竞态 ----

func TestPlaySessionSuperseded(t *testing.T) {
	srv := newRangeServer(t, testData(3<<20), true)
	defer srv.Close()
	reset := func() { CloseStreamProxy() }
	defer reset()

	// 会话 1 开始后，会话 2 抢先：会话 1 的代理完成时必须作废且不注册。
	tok1 := beginPlayback()
	tok2 := beginPlayback()
	if tok1 == tok2 {
		t.Fatal("令牌必须单调递增")
	}

	var (
		wg         sync.WaitGroup
		mu         sync.Mutex
		err1       error
		url1, url2 string
	)
	wg.Add(2)
	go func() {
		defer wg.Done()
		u, e := startProxyFor(tok1, srv.URL, 2)
		mu.Lock()
		err1 = e
		url1 = u
		mu.Unlock()
	}()
	go func() {
		defer wg.Done()
		u, _ := startProxyFor(tok2, srv.URL, 2)
		mu.Lock()
		url2 = u
		mu.Unlock()
	}()
	wg.Wait()

	if !errors.Is(err1, errPlaySuperseded) {
		t.Errorf("旧会话的代理应返回 errPlaySuperseded, got %v", err1)
	}
	if url1 != "" {
		t.Error("旧会话不得返回代理 URL")
	}
	if url2 == "" {
		t.Error("新会话应成功建立代理")
	}
	proxyMu.Lock()
	cur := activeProxy
	proxyMu.Unlock()
	if cur == nil {
		t.Error("最新会话的代理应注册为 activeProxy")
	}
}

func TestStalePlaybackTokenDoesNotSignal(t *testing.T) {
	// playSessionValid：旧令牌必须失效——防止旧请求回投 videoSrc 覆盖新请求。
	tok := beginPlayback()
	beginPlayback() // 新请求
	if playSessionValid(tok) {
		t.Error("旧令牌应失效")
	}
}

// ---- 3. ParseAsync Watchdog ----

func TestParseWatchdogDoesNotOverwriteSuccess(t *testing.T) {
	// 回归：解析成功后 55s watchdog 不得把成功状态覆盖成「超时」。
	// 测试把 watchdog 时长调小到 120ms，解析用快速页面（<120ms 完成），
	// 等 600ms（watchdog 早已到点）后断言没有超时错误。
	old := parseWatchdogMs
	parseWatchdogMs = 120
	defer func() { parseWatchdogMs = old }()

	// 队列化 UI 投递器：signal.safe 回调只入队，由本测试 goroutine 执行——
	// 忠实模拟生产的 UI 单线程模型（-race 下后台 goroutine 内联回调与主
	// goroutine 直读 getter 的并发写读是测试模型失真，不是产品缺陷）。
	q := make(chan func(), 256)
	oldPost := signal.SetUIPost(func(fn func()) bool { q <- fn; return true })
	defer signal.SetUIPost(oldPost)
	drain := func() {
		for {
			select {
			case fn := <-q:
				fn()
			default:
				return
			}
		}
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte(`<html><body><video src="http://cdn.example.com/v.mp4"></video></body></html>`))
	}))
	defer srv.Close()

	parsing(false)
	parseErr("")
	parseMsg("")
	ParseAsync(srv.URL)
	deadline := time.Now().Add(4 * time.Second)
	success := false
	for time.Now().Before(deadline) {
		drain()
		if !parsing() && parseMsg() != "" && parseMsg() != "正在同步 Cookie…" {
			success = true
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	drain()
	if !success {
		t.Fatalf("解析未在期限内结束: msg=%q err=%q", parseMsg(), parseErr())
	}
	if strings.Contains(parseErr(), "超时") {
		t.Fatalf("解析成功后 watchdog 不得报超时: %q", parseErr())
	}
	time.Sleep(300 * time.Millisecond) // 越过 watchdog 时点
	drain()                            // watchdog 若触发，其回投也在这里落地
	if strings.Contains(parseErr(), "超时") {
		t.Fatalf("watchdog 到点后仍覆盖了成功状态: %q", parseErr())
	}
}

// ---- 4. Cookie 按域隔离 ----

func TestScopedHeadersForDomain(t *testing.T) {
	reset := func() { sniffer.ClearGlobalHeaders() }
	reset()
	defer reset()

	sniffer.SetCookieFor("site-a.com", "sid=secret; session=xyz")
	sniffer.SetGlobalHeader("Referer", "https://site-a.com/watch")

	// 同站（含子域）：携带 Cookie。
	h := sniffer.ScopedHeadersFor("https://www.site-a.com/v/1.mp4", nil)
	if h["Cookie"] == "" {
		t.Error("同站请求应携带 Cookie")
	}
	// 第三方 CDN：剔除 Cookie。
	h = sniffer.ScopedHeadersFor("https://cdn.example-cdn.net/v/seg-1.ts", nil)
	if h["Cookie"] != "" {
		t.Errorf("第三方 CDN 不得携带 A 站 Cookie, got %q", h["Cookie"])
	}
	if h["Referer"] == "" {
		t.Error("Referer 非凭据头不受域过滤影响（CDN 防盗链需要）")
	}
	// 伪装同域后缀（notsite-a.com）不得放行。
	h = sniffer.ScopedHeadersFor("https://notsite-a.com/v.mp4", nil)
	if h["Cookie"] != "" {
		t.Errorf("后缀伪装域不得携带 Cookie, got %q", h["Cookie"])
	}
	// 无归属域（GX_COOKIE/文件导入）：保持旧口径全发，不破坏现有行为。
	sniffer.SetCookie("file-imported=1")
	h = sniffer.ScopedHeadersFor("https://anywhere.example/v.mp4", nil)
	if h["Cookie"] == "" {
		t.Error("无归属域时应保持旧口径全局携带")
	}
}

// ---- 5. HLS 统一取消 ----

func TestFetchHLSCanceledContext(t *testing.T) {
	old := maxHLSItems
	maxHLSItems = 5
	defer func() { maxHLSItems = old }()

	ctx, cancel := context.WithCancel(context.Background())
	cancel() // 取消发生在任务开始前：解析阶段立即中断
	var got FetchProgress
	FetchHLSCtx(ctx, "http://127.0.0.1:1/x.m3u8", "/tmp/should-not-exist.mp4", 2, func(p FetchProgress) {
		got = p
	})
	if got.State != "canceled" {
		t.Errorf("取消的 HLS 任务应回投 canceled, got %+v", got)
	}
}

func TestFetchHLSRejectsHugePlaylist(t *testing.T) {
	old := maxHLSItems
	maxHLSItems = 3
	defer func() { maxHLSItems = old }()

	// 4 个分片超过上限 3：应在下载前中止并报错。
	var lines []string
	for i := 0; i < 4; i++ {
		lines = append(lines, "#EXTINF:4.0,", "seg"+string(rune('a'+i))+".ts")
	}
	pl := "#EXTM3U\n#EXT-X-TARGETDURATION:5\n" + strings.Join(lines, "\n")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, ".m3u8") {
			_, _ = w.Write([]byte(pl))
			return
		}
		_, _ = w.Write([]byte("seg"))
	}))
	defer srv.Close()

	var last FetchProgress
	FetchHLS(srv.URL+"/x.m3u8", "/tmp/huge-test.mp4", 2, func(p FetchProgress) { last = p })
	if last.State != "error" || !strings.Contains(last.ErrMsg, "分片过多") {
		t.Errorf("超限播放列表应报「分片过多」, got %+v", last)
	}
}
