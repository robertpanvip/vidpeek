package main

// 多段并行缓冲的单元测试。
//
// 覆盖"多段缓冲"的核心契约：
//   - 预取窗口会从读位置提前并行拉取多个 Range 段（不是单连接顺序拉）；
//   - ReadAt 任意偏移可读、seek 正确、越界返回 EOF；
//   - 服务端不支持 Range 时降级为顺序流式缓冲；
//   - 块规划边界正确。

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"testing"
	"time"
)

// testData 生成可校验的确定性字节流。
func testData(n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(i % 251)
	}
	return b
}

// rangeServer 模拟视频源。supportRange=false 时忽略 Range 头整段返回。
// 记录每次 206 请求的 start 偏移，用于验证"多段并行预取"。
type rangeServer struct {
	*httptest.Server
	data []byte
	withRange bool

	mu     sync.Mutex
	starts []int64
}

func newRangeServer(t *testing.T, data []byte, withRange bool) *rangeServer {
	t.Helper()
	s := &rangeServer{data: data, withRange: withRange}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "video/mp4")
		if !s.withRange {
			w.Header().Set("Content-Length", strconv.Itoa(len(s.data)))
			if r.Method != http.MethodHead {
				_, _ = w.Write(s.data)
			}
			return
		}
		w.Header().Set("Accept-Ranges", "bytes")
		rg := r.Header.Get("Range")
		if rg == "" {
			w.Header().Set("Content-Length", strconv.Itoa(len(s.data)))
			if r.Method != http.MethodHead {
				_, _ = w.Write(s.data)
			}
			return
		}
		start, end, ok := parseReqRange(rg, int64(len(s.data)))
		if !ok {
			w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", len(s.data)))
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
			return
		}
		s.mu.Lock()
		s.starts = append(s.starts, start)
		s.mu.Unlock()
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(s.data)))
		w.Header().Set("Content-Length", strconv.FormatInt(end-start+1, 10))
		w.WriteHeader(http.StatusPartialContent)
		if r.Method != http.MethodHead {
			_, _ = w.Write(s.data[start : end+1])
		}
	}))
	return s
}

func (s *rangeServer) requestedStarts() []int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]int64(nil), s.starts...)
}

func TestPlanChunks(t *testing.T) {
	chunks := planChunks(10, 4)
	want := [][2]int64{{0, 3}, {4, 7}, {8, 9}}
	if len(chunks) != len(want) {
		t.Fatalf("chunk 数量 = %d, 期望 %d: %+v", len(chunks), len(want), chunks)
	}
	for i, w := range want {
		if chunks[i].start != w[0] || chunks[i].end != w[1] {
			t.Fatalf("chunk[%d] = {%d,%d}, 期望 {%d,%d}", i, chunks[i].start, chunks[i].end, w[0], w[1])
		}
	}
	if got := planChunks(0, 4); len(got) != 0 {
		t.Fatalf("total=0 应无 chunk, got %+v", got)
	}
	if got := planChunks(3, 4); len(got) != 1 || got[0].end != 2 {
		t.Fatalf("total<chunkSize 应为单块且 end=total-1: %+v", got)
	}
}

func TestParseReqRange(t *testing.T) {
	cases := []struct {
		hdr      string
		total    int64
		start    int64
		end      int64
		ok       bool
	}{
		{"bytes=0-99", 1000, 0, 99, true},
		{"bytes=100-", 1000, 100, 999, true},
		{"bytes=-50", 1000, 950, 999, true},
		{"bytes=500-2000", 1000, 500, 999, true},
		{"", 1000, 0, 999, true},
		{"bytes=1000-", 1000, 0, 0, false},
		{"garbage", 1000, 0, 0, false},
	}
	for _, c := range cases {
		start, end, ok := parseReqRange(c.hdr, c.total)
		if ok != c.ok || (ok && (start != c.start || end != c.end)) {
			t.Errorf("parseReqRange(%q,%d) = (%d,%d,%v), 期望 (%d,%d,%v)",
				c.hdr, c.total, start, end, ok, c.start, c.end, c.ok)
		}
	}
}

// TestRangeBufferMultiSegmentPrefetch 是"多段缓冲"的关键断言：
// 只读头部后，预取窗口应已向服务端发出多个不同起点的 Range 请求。
func TestRangeBufferMultiSegmentPrefetch(t *testing.T) {
	data := testData(64 << 10) // 64KB
	srv := newRangeServer(t, data, true)
	defer srv.Close()

	rb, err := NewRangeBuffer(srv.URL, 4, WithChunkSize(4096), WithLookahead(8))
	if err != nil {
		t.Fatalf("NewRangeBuffer: %v", err)
	}
	defer rb.Close()

	head := make([]byte, 32)
	if n, err := rb.ReadAt(head, 0); err != nil || n != len(head) {
		t.Fatalf("读头部 n=%d err=%v", n, err)
	}
	if !bytes.Equal(head, data[:len(head)]) {
		t.Fatal("头部字节不一致")
	}

	// 等预取窗口把后续段拉下来。
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if len(srv.requestedStarts()) >= 2 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	starts := srv.requestedStarts()
	if len(starts) < 2 {
		t.Fatalf("期望多段并行预取（>=2 个 Range 请求），实际 %d 个: %v", len(starts), starts)
	}
	distinct := map[int64]bool{}
	for _, s := range starts {
		distinct[s] = true
	}
	if len(distinct) < 2 {
		t.Fatalf("期望多个不同起点的段，实际起点集合: %v", distinct)
	}
}

func TestRangeBufferReadAllAndSeek(t *testing.T) {
	data := testData(48 << 10)
	srv := newRangeServer(t, data, true)
	defer srv.Close()

	rb, err := NewRangeBuffer(srv.URL, 4, WithChunkSize(4096), WithLookahead(4))
	if err != nil {
		t.Fatalf("NewRangeBuffer: %v", err)
	}
	defer rb.Close()

	// 顺序读完整文件（模拟 ffmpeg 从头播）。
	buf := make([]byte, 7777)
	pos := 0
	for pos < len(data) {
		n, err := rb.ReadAt(buf, int64(pos))
		if err != nil && err != io.EOF {
			t.Fatalf("ReadAt@%d: %v", pos, err)
		}
		if n == 0 {
			t.Fatalf("ReadAt@%d 返回 0 字节", pos)
		}
		if !bytes.Equal(buf[:n], data[pos:pos+n]) {
			t.Fatalf("@%d 数据不一致", pos)
		}
		pos += n
	}

	// seek 到中部、尾部、任意对齐位置（模拟拖动进度条）。
	for _, off := range []int{1, 12345, len(data) / 2, len(data) - 100} {
		b := make([]byte, 128)
		n, err := rb.ReadAt(b, int64(off))
		if err != nil && err != io.EOF {
			t.Fatalf("seek ReadAt@%d: %v", off, err)
		}
		want := data[off:]
		if len(want) > len(b) {
			want = want[:len(b)]
		}
		if !bytes.Equal(b[:n], want[:n]) {
			t.Fatalf("seek@%d 数据不一致", off)
		}
	}

	if n, err := rb.ReadAt(make([]byte, 4), int64(len(data))); err != io.EOF || n != 0 {
		t.Fatalf("越界读应返回 EOF, got n=%d err=%v", n, err)
	}
}

func TestRangeBufferNoRangeFallback(t *testing.T) {
	data := testData(20 << 10)
	srv := newRangeServer(t, data, false)
	defer srv.Close()

	rb, err := NewRangeBuffer(srv.URL, 4, WithChunkSize(4096))
	if err != nil {
		t.Fatalf("NewRangeBuffer: %v", err)
	}
	defer rb.Close()

	if !rb.NoRange() {
		t.Fatal("无 Range 源应标记 NoRange=true")
	}

	buf := make([]byte, 1000)
	pos := 0
	for pos < len(data) {
		n, err := rb.ReadAt(buf, int64(pos))
		if err != nil && err != io.EOF {
			t.Fatalf("ReadAt@%d: %v", pos, err)
		}
		if n == 0 {
			t.Fatalf("ReadAt@%d 返回 0 字节", pos)
		}
		if !bytes.Equal(buf[:n], data[pos:pos+n]) {
			t.Fatalf("@%d 降级读数据不一致", pos)
		}
		pos += n
	}
}

func TestRangeBufferBufferedGrows(t *testing.T) {
	data := testData(16 << 10)
	srv := newRangeServer(t, data, true)
	defer srv.Close()

	rb, err := NewRangeBuffer(srv.URL, 2, WithChunkSize(4096))
	if err != nil {
		t.Fatalf("NewRangeBuffer: %v", err)
	}
	defer rb.Close()

	if _, err := rb.ReadAt(make([]byte, 16), 0); err != nil {
		t.Fatalf("ReadAt: %v", err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if rb.Buffered() >= 2*4096 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if got := rb.Buffered(); got < 2*4096 {
		t.Fatalf("已缓冲字节应 >= 2 块 (8192), got %d", got)
	}
	if rb.Size() != int64(len(data)) {
		t.Fatalf("Size=%d, 期望 %d", rb.Size(), len(data))
	}
}

// TestRangeBufferRetryOnFailure 验证：分片下载失败会自动重试，最终仍能读全。
// 本地服务器对第 0 块前 2 次返回 503，之后正常。
func TestRangeBufferRetryOnFailure(t *testing.T) {
	data := testData(64 << 10)
	var mu sync.Mutex
	fails := map[int64]int{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start, end, ok := parseReqRange(r.Header.Get("Range"), int64(len(data)))
		if !ok {
			http.Error(w, "bad range", http.StatusRequestedRangeNotSatisfiable)
			return
		}
		mu.Lock()
		if start == 0 && end > 1024 { // 只对首个数据块计数（探测的 bytes=0-0 放行）
			fails[start]++
		}
		n := fails[start]
		mu.Unlock()
		if start == 0 && end > 1024 && n <= 2 { // 首块前两次失败，第三次成功
			http.Error(w, "transient", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Accept-Ranges", "bytes")
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(data)))
		w.Header().Set("Content-Length", strconv.FormatInt(end-start+1, 10))
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(data[start : end+1])
	}))
	defer srv.Close()

	rb, err := NewRangeBuffer(srv.URL, 2, WithChunkSize(16<<10))
	if err != nil {
		t.Fatalf("NewRangeBuffer: %v", err)
	}
	defer rb.Close()

	buf := make([]byte, len(data))
	n, err := rb.ReadAt(buf, 0)
	if err != nil {
		t.Fatalf("失败重试后仍报错: %v", err)
	}
	if n != len(data) || !bytes.Equal(buf, data) {
		t.Fatalf("重试后数据不一致: n=%d", n)
	}
	mu.Lock()
	got := fails[0]
	mu.Unlock()
	if got < 3 {
		t.Fatalf("期望至少 3 次尝试（2 失败 + 1 成功），实际 %d", got)
	}
}

// TestPlanChunksWithHead 验证起播加速切块：开头 headCount 块用 headSize，
// 后续恢复 chunkSize；headSize<=0 时退化为均匀切块（等价 planChunks）。
func TestPlanChunksWithHead(t *testing.T) {
	// total=10*1024, chunkSize=4096, head=1024×2
	got := planChunksWithHead(10*1024, 4096, 1024, 2)
	if len(got) < 3 {
		t.Fatalf("应有至少 3 块，got %d", len(got))
	}
	wantHead := [][2]int64{{0, 1023}, {1024, 2047}}
	for i, w := range wantHead {
		if got[i].start != w[0] || got[i].end != w[1] {
			t.Errorf("head chunk[%d] = {%d,%d}, want {%d,%d}", i, got[i].start, got[i].end, w[0], w[1])
		}
	}
	// 第 3 块起应恢复 4096
	if got[2].start != 2048 || got[2].end != 2048+4096-1 {
		t.Errorf("第 3 块应恢复常规大小，got {%d,%d}", got[2].start, got[2].end)
	}
	// 块必须连续无重叠、末块收尾到 total-1。
	var prev int64 = -1
	for i, c := range got {
		if c.start != prev+1 {
			t.Fatalf("chunk[%d] 不连续: start=%d prev=%d", i, c.start, prev)
		}
		prev = c.end
	}
	if prev != 10*1024-1 {
		t.Errorf("末块 end=%d, want %d", prev, 10*1024-1)
	}
	// 退化路径：headSize=0 应与 planChunks 完全一致。
	a := planChunksWithHead(10000, 4096, 0, 2)
	b := planChunks(10000, 4096)
	if len(a) != len(b) {
		t.Fatalf("退化路径块数不同: %d vs %d", len(a), len(b))
	}
	for i := range a {
		if a[i].start != b[i].start || a[i].end != b[i].end {
			t.Fatalf("退化路径 chunk[%d] 不同", i)
		}
	}
}

func TestRangeBufferHeadChunkIndexAlignment(t *testing.T) {
	// 回归：ReadAt 用 off/chunkSize 整除定位块下标，而 WithHeadChunkSize 的
	// 头块（128KB）与常规块（1MB）大小不同——读偏移落在头块边界时算出错误
	// 的 first/last，拷贝区间为空，ReadAt 返回 n=0 且 err=nil。代理把这当成
	// 无数据直接断流，ffmpeg 在头块末尾 EOF：状态 playing 但画面全黑
	// （omofuna 精品线路「播放没画面」的根因）。正确行为是按块边界二分定位。
	data := testData(3 << 20) // 3MB：2 头块(128KB) + 2 常规块(1MB) + 余量
	srv := newRangeServer(t, data, true)
	defer srv.Close()

	rb, err := NewRangeBuffer(srv.URL, 4,
		WithChunkSize(1<<20), WithLookahead(16),
		WithHeadChunkSize(128<<10, 2))
	if err != nil {
		t.Fatalf("NewRangeBuffer: %v", err)
	}
	defer rb.Close()

	// 1) 头块边界处读（旧实现在 128K 处返回 n=0 → 代理断流）。
	buf := make([]byte, 200<<10)
	n, err := rb.ReadAt(buf, 128<<10)
	if err != nil && err != io.EOF {
		t.Fatalf("ReadAt@128K: %v", err)
	}
	if n != len(buf) {
		t.Fatalf("ReadAt@128K 读到 %d 字节, want %d（头块下标错位）", n, len(buf))
	}
	if !bytes.Equal(buf, data[128<<10:128<<10+len(buf)]) {
		t.Fatal("ReadAt@128K 数据不一致")
	}

	// 2) 顺序读完整文件（模拟 ffmpeg 从头播，等价于用户看到的黑屏路径）。
	pos := 0
	small := make([]byte, 64<<10)
	for pos < len(data) {
		n, err := rb.ReadAt(small, int64(pos))
		if err != nil && err != io.EOF {
			t.Fatalf("顺序 ReadAt@%d: %v", pos, err)
		}
		if n == 0 {
			t.Fatalf("顺序 ReadAt@%d 返回 0 字节（断流点）", pos)
		}
		if !bytes.Equal(small[:n], data[pos:pos+n]) {
			t.Fatalf("顺序读 @%d 数据不一致", pos)
		}
		pos += n
	}

	// 3) 从常规块中段 seek 读取（模拟拖进度条）。
	off := 1500 << 10
	n, err = rb.ReadAt(small, int64(off))
	if err != nil && err != io.EOF {
		t.Fatalf("seek ReadAt@%d: %v", off, err)
	}
	if n != len(small) || !bytes.Equal(small, data[off:off+len(small)]) {
		t.Fatalf("seek@%d 数据不一致 n=%d", off, n)
	}
}
