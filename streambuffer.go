package main

// streambuffer.go —— 多段并行 Range 缓冲（边下边播的核心）。
//
// 与"整文件下载到落盘"的 download.Task 不同，RangeBuffer 是面向播放的内存缓冲：
//  1. 探测远端大小与 Range 支持；
//  2. 把文件切成 chunk，N 个 worker 并行 HTTP Range 拉取；
//  3. 维护从读位置向前的预取窗口（lookahead 个 chunk），实现"多段缓冲"；
//  4. ReadAt 任意偏移可读（seek 友好），缺失段优先级提前到队首；
//  5. 服务端不支持 Range 时降级为单连接顺序流式缓冲。
//
// 本地 HTTP 代理（streamproxy.go）把 ReadAt 暴露给 ffmpeg，ffmpeg 就能像读本地
// 文件一样获得多段并行预取的流畅体验。

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// rchunk 是一个缓冲块（含端点）。
type rchunk struct {
	start, end int64
	state      int // chunkPending / chunkLoading / chunkReady / chunkFailed
	data       []byte
	err        error
	scheduled  bool
}

const (
	chunkPending = iota
	chunkLoading
	chunkReady
	chunkFailed
)

// chunkMaxAttempts 是单个分片的最大下载尝试次数（含首次）。
const chunkMaxAttempts = 5

// chunkTimeout 按块大小给出自适应超时：按最低 100KB/s 估算下载时间，
// 再留 4 倍余量，钳制到 [20s, 5min]。慢速 CDN 的大块不再被一刀切成 30s 超时。
func chunkTimeout(size int64) time.Duration {
	const minRate = 100 << 10 // 100 KB/s 保底速率
	d := time.Duration(float64(size) / float64(minRate) * float64(time.Second) * 4)
	if d < 20*time.Second {
		d = 20 * time.Second
	}
	if d > 5*time.Minute {
		d = 5 * time.Minute
	}
	return d
}

// planChunks 把 [0,total) 按 chunkSize 切片；末块以 total-1 收尾。
func planChunks(total, chunkSize int64) []rchunk {
	if total <= 0 {
		return nil
	}
	if chunkSize <= 0 {
		chunkSize = 1 << 20
	}
	out := make([]rchunk, 0, (total+chunkSize-1)/chunkSize)
	for s := int64(0); s < total; s += chunkSize {
		e := s + chunkSize - 1
		if e >= total {
			e = total - 1
		}
		out = append(out, rchunk{start: s, end: e, state: chunkPending})
	}
	return out
}

// BufferOption 配置 RangeBuffer。
type BufferOption func(*RangeBuffer)

func WithChunkSize(n int64) BufferOption {
	return func(b *RangeBuffer) {
		if n > 0 {
			b.chunkSize = n
		}
	}
}

func WithLookahead(n int) BufferOption {
	return func(b *RangeBuffer) {
		if n > 0 {
			b.lookahead = n
		}
	}
}

// WithHeader 注入自定义请求头（Cookie / Authorization 等）。
func WithHeader(h map[string]string) BufferOption {
	return func(b *RangeBuffer) {
		b.header = h
	}
}

// RangeBuffer 是线程安全的多段缓冲。
type RangeBuffer struct {
	url       string
	header    map[string]string
	client    *http.Client
	ctx       context.Context
	cancel    context.CancelFunc

	total     int64
	noRange   bool
	chunkSize int64
	lookahead int
	chunks    []rchunk

	mu      sync.Mutex
	cond    *sync.Cond // 数据就绪 / 顺序流到达
	jobCond *sync.Cond // 任务入队
	jobs    []int
	closed  bool

	buffered int64 // 已下载字节累计

	// 无 Range 降级：单连接顺序流式缓冲。
	seqBuf     *bytes.Buffer
	seqDone    bool
	seqErr     error

	stopOnce sync.Once
	wg       sync.WaitGroup
}

// NewRangeBuffer 探测远端并启动预取 worker。
func NewRangeBuffer(rawURL string, threads int, opts ...BufferOption) (*RangeBuffer, error) {
	b := &RangeBuffer{
		url:       rawURL,
		chunkSize: 1 << 20, // 默认 1MB/段
		lookahead: 6,
		seqBuf:    &bytes.Buffer{},
	}
	for _, o := range opts {
		o(b)
	}
	if threads < 1 {
		threads = 4
	}
	if threads > 32 {
		threads = 32
	}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.DisableCompression = true // 压缩破坏 Range 语义
	// 不设全局超时：慢源单块可能要数十秒，30s 一刀切会误判失败。
	// 改用每请求 context 超时（见 chunkTimeout），按块大小与最低速率自适应。
	b.client = &http.Client{Transport: tr}
	b.ctx, b.cancel = context.WithCancel(context.Background())
	b.cond = sync.NewCond(&b.mu)
	b.jobCond = sync.NewCond(&b.mu)

	// probe 在 UI 线程同步调用（StartStreamProxy），设上限避免慢源卡住界面。
	probeCtx, probeCancel := context.WithTimeout(b.ctx, 8*time.Second)
	total, supportRange, err := b.probe(probeCtx)
	probeCancel()
	if err != nil {
		b.cancel()
		return nil, err
	}
	b.total = total
	b.noRange = !supportRange
	b.chunks = planChunks(total, b.chunkSize)

	if b.noRange {
		b.wg.Add(1)
		go b.seqWorker()
	} else {
		for i := 0; i < threads; i++ {
			b.wg.Add(1)
			go b.worker()
		}
		b.mu.Lock()
		b.ensureWindow(0) // 起播：先把头部若干段铺满
		b.mu.Unlock()
	}
	return b, nil
}

// probe 探测总大小与 Range 支持：HEAD 优先，拿不到用 GET Range: bytes=0-0。
func (b *RangeBuffer) probe(ctx context.Context) (total int64, supportRange bool, err error) {
	headReq, _ := http.NewRequestWithContext(ctx, http.MethodHead, b.url, nil)
	b.setHeaders(headReq)
	if resp, e := b.client.Do(headReq); e == nil {
		resp.Body.Close()
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			total = resp.ContentLength
			supportRange = strings.EqualFold(strings.TrimSpace(resp.Header.Get("Accept-Ranges")), "bytes")
			if total > 0 && supportRange {
				return total, true, nil
			}
		}
	}

	getReq, _ := http.NewRequestWithContext(ctx, http.MethodGet, b.url, nil)
	getReq.Header.Set("Range", "bytes=0-0")
	b.setHeaders(getReq)
	resp, e := b.client.Do(getReq)
	if e != nil {
		return 0, false, fmt.Errorf("探测 %q 失败: %w", b.url, e)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusPartialContent {
		return contentRangeTotal(resp.Header.Get("Content-Range")), true, nil
	}
	// 服务端忽略 Range：整段返回，从 Content-Length 取大小。
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return resp.ContentLength, false, nil
	}
	return 0, false, fmt.Errorf("探测 %q 返回 HTTP %d", b.url, resp.StatusCode)
}

func (b *RangeBuffer) setHeaders(req *http.Request) {
	req.Header.Set("User-Agent", hlsUA)
	for k, v := range b.header {
		req.Header.Set(k, v)
	}
}

// contentRangeTotal 从 "bytes 0-0/1234" 取 1234。
func contentRangeTotal(cr string) int64 {
	i := strings.LastIndexByte(cr, '/')
	if i < 0 {
		return 0
	}
	n, _ := strconv.ParseInt(strings.TrimSpace(cr[i+1:]), 10, 64)
	return n
}

// ensureWindow 调度 [center, center+lookahead] 内所有未调度块（调用方持锁）。
func (b *RangeBuffer) ensureWindow(center int) {
	if len(b.chunks) == 0 {
		return
	}
	if center < 0 {
		center = 0
	}
	last := center + b.lookahead
	if last >= len(b.chunks) {
		last = len(b.chunks) - 1
	}
	added := false
	for i := center; i <= last; i++ {
		c := &b.chunks[i]
		if c.state == chunkPending && !c.scheduled {
			c.scheduled = true
			b.jobs = append(b.jobs, i)
			added = true
		}
	}
	if added {
		b.jobCond.Broadcast()
	}
}

// worker 从队首取块并行下载。
func (b *RangeBuffer) worker() {
	defer b.wg.Done()
	for {
		b.mu.Lock()
		for len(b.jobs) == 0 && !b.closed {
			b.jobCond.Wait()
		}
		if b.closed {
			b.mu.Unlock()
			return
		}
		idx := b.jobs[0]
		b.jobs = b.jobs[1:]
		c := &b.chunks[idx]
		if c.state == chunkReady || c.state == chunkLoading {
			b.mu.Unlock()
			continue
		}
		c.state = chunkLoading
		c.scheduled = false
		b.mu.Unlock()

		// 失败重试：慢速/抖动源上单块请求可能超时或短暂 5xx，重试而非永久 failed。
		var data []byte
		var err error
		for attempt := 0; attempt < chunkMaxAttempts; attempt++ {
			if attempt > 0 {
				// 指数退避：100ms / 200ms / 400ms，且可被 Close 打断。
				backoff := time.Duration(100<<uint(attempt-1)) * time.Millisecond
				select {
				case <-time.After(backoff):
				case <-b.ctx.Done():
					b.mu.Lock()
					b.mu.Unlock()
					return
				}
			}
			data, err = b.fetchChunk(idx)
			if err == nil {
				break
			}
		}

		b.mu.Lock()
		if b.closed {
			b.mu.Unlock()
			return
		}
		cc := &b.chunks[idx]
		if err != nil {
			cc.state = chunkFailed
			cc.err = err
		} else {
			b.buffered += int64(len(data))
			cc.state = chunkReady
			cc.data = data
			cc.err = nil
		}
		b.cond.Broadcast()
		b.mu.Unlock()
	}
}

// fetchChunk 拉单个块。服务端忽略 Range（返回 200）时读全量再切片兜底。
func (b *RangeBuffer) fetchChunk(idx int) ([]byte, error) {
	c := b.chunks[idx]
	want := int(c.end - c.start + 1)
	reqCtx, cancel := context.WithTimeout(b.ctx, chunkTimeout(int64(want)))
	defer cancel()
	req, _ := http.NewRequestWithContext(reqCtx, http.MethodGet, b.url, nil)
	req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", c.start, c.end))
	b.setHeaders(req)
	resp, err := b.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusPartialContent {
		data := make([]byte, want)
		if _, err := io.ReadFull(resp.Body, data); err != nil {
			return nil, err
		}
		return data, nil
	}
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		all, err := io.ReadAll(io.LimitReader(resp.Body, 1<<30))
		if err != nil {
			return nil, err
		}
		if c.start >= int64(len(all)) {
			return nil, fmt.Errorf("降级读越界: start=%d len=%d", c.start, len(all))
		}
		end := int(c.end + 1)
		if end > len(all) {
			end = len(all)
		}
		return all[int(c.start):end], nil
	}
	return nil, fmt.Errorf("HTTP %d: %s", resp.StatusCode, b.url)
}

// seqWorker 无 Range 时单连接顺序拉取。
func (b *RangeBuffer) seqWorker() {
	defer b.wg.Done()
	req, _ := http.NewRequestWithContext(b.ctx, http.MethodGet, b.url, nil)
	b.setHeaders(req)
	resp, err := b.client.Do(req)
	if err != nil {
		b.mu.Lock()
		b.seqErr = err
		b.cond.Broadcast()
		b.mu.Unlock()
		return
	}
	defer resp.Body.Close()
	buf := make([]byte, 64<<10)
	for {
		n, e := resp.Body.Read(buf)
		if n > 0 {
			b.mu.Lock()
			_, _ = b.seqBuf.Write(buf[:n])
			b.buffered += int64(n)
			b.cond.Broadcast()
			b.mu.Unlock()
		}
		if e != nil {
			b.mu.Lock()
			if e != io.EOF {
				b.seqErr = e
			}
			b.seqDone = true
			b.cond.Broadcast()
			b.mu.Unlock()
			return
		}
	}
}

// ReadAt 实现 io.ReaderAt：任意偏移可读，缺失块等待下载完成。
func (b *RangeBuffer) ReadAt(p []byte, off int64) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if off < 0 {
		return 0, fmt.Errorf("负偏移 %d", off)
	}
	if b.noRange {
		return b.readAtSeq(p, off)
	}
	if off >= b.total {
		return 0, io.EOF
	}
	first := int(off / b.chunkSize)
	if first >= len(b.chunks) {
		return 0, io.EOF
	}
	lastOff := off + int64(len(p)) - 1
	if lastOff >= b.total {
		lastOff = b.total - 1
	}
	last := int(lastOff / b.chunkSize)

	// 读位置前移：调度新一轮预取窗口。
	b.mu.Lock()
	b.ensureWindow(first)
	b.mu.Unlock()

	n := 0
	for idx := first; idx <= last; idx++ {
		b.mu.Lock()
		c := &b.chunks[idx]
		for c.state != chunkReady && c.state != chunkFailed && !b.closed {
			// 紧急块（当前要读）插到队首，优先于预取块。
			if c.state == chunkPending && !c.scheduled {
				c.scheduled = true
				b.jobs = append([]int{idx}, b.jobs...)
				b.jobCond.Broadcast()
			}
			b.cond.Wait()
		}
		if b.closed {
			b.mu.Unlock()
			return n, io.EOF
		}
		if c.state == chunkFailed {
			err := c.err
			b.mu.Unlock()
			return n, err
		}
		data := c.data
		b.mu.Unlock()

		cs := c.start
		if cur := off + int64(n); cur > cs {
			cs = cur
		}
		ce := c.end
		if lastOff < ce {
			ce = lastOff
		}
		m := copy(p[n:], data[cs-c.start:ce-c.start+1])
		n += m

		b.mu.Lock()
		b.ensureWindow(idx + 1)
		b.mu.Unlock()
	}
	return n, nil
}

func (b *RangeBuffer) readAtSeq(p []byte, off int64) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	need := off + int64(len(p))
	for int64(b.seqBuf.Len()) < need && !b.seqDone && b.seqErr == nil && !b.closed {
		b.cond.Wait()
	}
	if b.seqErr != nil {
		return 0, b.seqErr
	}
	if b.closed {
		return 0, io.EOF
	}
	avail := int64(b.seqBuf.Len()) - off
	if avail <= 0 {
		return 0, io.EOF
	}
	if avail > int64(len(p)) {
		avail = int64(len(p))
	}
	copy(p[:avail], b.seqBuf.Bytes()[off:off+avail])
	return int(avail), nil
}

func (b *RangeBuffer) Size() int64 {
	return b.total
}

func (b *RangeBuffer) NoRange() bool {
	return b.noRange
}

func (b *RangeBuffer) Buffered() int64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buffered
}

// Close 停止所有 worker 并释放连接；可重复调用。
func (b *RangeBuffer) Close() {
	b.stopOnce.Do(func() {
		b.mu.Lock()
		b.closed = true
		b.cond.Broadcast()
		b.jobCond.Broadcast()
		b.mu.Unlock()
		b.cancel()
		b.wg.Wait()
		b.client.CloseIdleConnections()
	})
}
