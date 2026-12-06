package main

// 播放位置优先调度测试：验证缓冲策略以"播放进度所在块"为绝对优先，
// 后台预取块的下载不能拖住播放指针。

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

// gate 是可重复 open 的阻塞门，用于让某个 Range 请求"卡住"直到释放。
type gate struct {
	once sync.Once
	ch   chan struct{}
}

func newGate() *gate { return &gate{ch: make(chan struct{})} }
func (g *gate) open() { g.once.Do(func() { close(g.ch) }) }

// gatedRangeServer 每个 Range 请求可独立阻塞，直到对应 gate 被释放。
// 这样能构造"预取块卡住、播放块必须抢先/抢占"的确定性场景。
type gatedRangeServer struct {
	*httptest.Server
	data []byte

	mu    sync.Mutex
	gates map[int64]*gate
	start []int64 // 请求到达顺序（按块起始偏移）
}

func newGatedRangeServer(t *testing.T, data []byte) *gatedRangeServer {
	t.Helper()
	g := &gatedRangeServer{data: data, gates: map[int64]*gate{}}
	g.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Accept-Ranges", "bytes")
		if r.Method == http.MethodHead {
			w.Header().Set("Content-Length", fmt.Sprint(len(data)))
			return
		}
		rg := r.Header.Get("Range")
		if rg == "" {
			w.Header().Set("Content-Length", fmt.Sprint(len(data)))
			_, _ = w.Write(data)
			return
		}
		start, end, ok := parseReqRange(rg, int64(len(data)))
		if !ok {
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
			return
		}
		g.mu.Lock()
		g.start = append(g.start, start)
		gt := g.gates[start]
		g.mu.Unlock()
		if gt != nil {
			<-gt.ch // 模拟慢预取块，卡住响应
		}
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(data)))
		w.Header().Set("Content-Length", fmt.Sprint(end-start+1))
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(data[start : end+1])
	}))
	return g
}

func (g *gatedRangeServer) block(start int64) *gate {
	gt := newGate()
	g.mu.Lock()
	g.gates[start] = gt
	g.mu.Unlock()
	return gt
}

func (g *gatedRangeServer) releaseAll() {
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, gt := range g.gates {
		gt.open()
	}
}

func (g *gatedRangeServer) requestedStarts() []int64 {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]int64(nil), g.start...)
}

func waitStart(t *testing.T, srv *gatedRangeServer, start int64, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		for _, s := range srv.requestedStarts() {
			if s == start {
				return
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("块 %d 未被请求, starts=%v", start, srv.requestedStarts())
}

// TestPlaybackBlockDoesNotQueueBehindPrefetch 验证：播放块已随预取窗口入队时，
// 一旦被播放指针读取，必须被提到队首，先于更早入队的预取块被下载。
// 旧实现只在 pending && !scheduled 时插队，已 scheduled 的播放块会排到队尾。
func TestPlaybackBlockDoesNotQueueBehindPrefetch(t *testing.T) {
	const chunk = 4096
	data := testData(6 * chunk)
	srv := newGatedRangeServer(t, data)
	defer srv.Close()
	defer srv.releaseAll()

	gate0 := srv.block(0) // worker 卡在块0

	rb, err := NewRangeBuffer(srv.URL, 1, WithChunkSize(chunk), WithLookahead(4))
	if err != nil {
		t.Fatalf("NewRangeBuffer: %v", err)
	}
	defer rb.Close()

	// 单 worker：ensureWindow(0) 让块0..4 入 jobs，worker 卡在块0。
	waitStart(t, srv, 0, 2*time.Second)
	time.Sleep(50 * time.Millisecond) // 让 jobs=[1,2,3,4] 稳定

	// 播放指针 seek 到块4（已 scheduled 在 jobs 尾部）。
	done := make(chan struct{})
	go func() {
		_, _ = rb.ReadAt(make([]byte, 64), 4*chunk)
		close(done)
	}()
	time.Sleep(100 * time.Millisecond) // 给 ReadAt 标记紧急的时间

	gate0.open() // 释放 worker

	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatalf("播放块4 未在 3s 内完成, starts=%v", srv.requestedStarts())
	}

	// 确定性断言：块4 必须在块1 之前被请求（插队生效）。
	idx1, idx4 := -1, -1
	for i, s := range srv.requestedStarts() {
		if s == chunk && idx1 < 0 {
			idx1 = i
		}
		if s == 4*chunk && idx4 < 0 {
			idx4 = i
		}
	}
	if idx4 < 0 {
		t.Fatalf("播放块4 从未被请求, starts=%v", srv.requestedStarts())
	}
	if idx1 >= 0 && idx4 > idx1 {
		t.Fatalf("播放块4 排在预取块1 之后（插队未生效）: starts=%v", srv.requestedStarts())
	}
}

// TestPlaybackPreemptsBusyPrefetch 验证：当所有 worker 都被慢预取块占满时，
// 播放指针 seek 到一个未入队的远块，必须抢占（取消）最远的预取块，让 worker
// 转去服务播放块。旧实现无抢占，播放块无人接手会一直饿死。
func TestPlaybackPreemptsBusyPrefetch(t *testing.T) {
	const chunk = 4096
	data := testData(16 * chunk)
	srv := newGatedRangeServer(t, data)
	defer srv.Close()
	defer srv.releaseAll()

	// 3 个 worker 全部卡在预取块 0/1/2。
	g0 := srv.block(0)
	g1 := srv.block(chunk)
	g2 := srv.block(2 * chunk)

	rb, err := NewRangeBuffer(srv.URL, 3, WithChunkSize(chunk), WithLookahead(2))
	if err != nil {
		t.Fatalf("NewRangeBuffer: %v", err)
	}
	defer rb.Close()

	waitStart(t, srv, 0, 2*time.Second)
	waitStart(t, srv, chunk, 2*time.Second)
	waitStart(t, srv, 2*chunk, 2*time.Second)
	time.Sleep(50 * time.Millisecond)

	// 播放指针 seek 到块8（远超预取窗口，未入队），且不释放任何 gate。
	done := make(chan struct{})
	go func() {
		_, _ = rb.ReadAt(make([]byte, 64), 8*chunk)
		close(done)
	}()

	// 必须靠抢占在 3s 内完成；否则播放被慢预取饿死。
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatalf("播放块8 被慢预取饿死（抢占未生效）, starts=%v", srv.requestedStarts())
	}
	// 防止边界：确保 gate 变量被使用（释放由 releaseAll 完成）。
	_, _, _ = g0, g1, g2
}

// TestBufferedBytesMatchContent 播放优先优化后，读出的数据必须仍然正确（回归保护）。
func TestBufferedBytesMatchContent(t *testing.T) {
	const chunk = 4096
	data := testData(6 * chunk)
	srv := newGatedRangeServer(t, data)
	defer srv.Close()
	defer srv.releaseAll()

	rb, err := NewRangeBuffer(srv.URL, 3, WithChunkSize(chunk), WithLookahead(3))
	if err != nil {
		t.Fatalf("NewRangeBuffer: %v", err)
	}
	defer rb.Close()

	out := make([]byte, len(data))
	if n, err := rb.ReadAt(out, 0); err != nil || n != len(data) {
		t.Fatalf("ReadAll n=%d err=%v", n, err)
	}
	if !bytes.Equal(out, data) {
		t.Fatal("播放优先优化后数据不一致")
	}
}
