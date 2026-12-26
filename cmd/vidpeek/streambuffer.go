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
	"sort"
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
	urgent     bool // 播放指针所在/即将读的块，绝对优先于后台预取
	loadingID  uint64 // 本次下载的序号，用于识别被抢占取消的旧请求
}

// chunkPriority 决定取块顺序：紧急播放块 > 预取块。
type chunkPriority struct {
	idx    int
	urgent bool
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

// planChunksWithHead 与 planChunks 相同，但开头 headCount 块用较小的 headSize。
// 起播只需要文件头几帧，首块越小首帧到达越早（实测真实源 64KB 首块 1.6s、
// 1MB 首块 2.4s）；后续块恢复常规大小以保证吞吐。headSize<=0 时退化为
// 均匀切块（等价 planChunks）。
func planChunksWithHead(total, chunkSize, headSize int64, headCount int) []rchunk {
	if headSize <= 0 || headCount <= 0 || total <= 0 {
		return planChunks(total, chunkSize)
	}
	if chunkSize <= 0 {
		chunkSize = 1 << 20
	}
	out := make([]rchunk, 0, int((total+chunkSize-1)/chunkSize)+headCount)
	var s int64
	for i := 0; s < total; i++ {
		size := chunkSize
		if i < headCount {
			size = headSize
		}
		e := s + size - 1
		if e >= total {
			e = total - 1
		}
		out = append(out, rchunk{start: s, end: e, state: chunkPending})
		s = e + 1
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

// WithHeadChunkSize 设置开头 headCount 块的大小（起播加速）。默认关闭。
func WithHeadChunkSize(size int64, count int) BufferOption {
	return func(b *RangeBuffer) {
		if size > 0 && count > 0 {
			b.headChunkSize = size
			b.headChunkCount = count
		}
	}
}

// WithLookahead(n) 设置预取窗口长度。WithKeepBehind(n) 设置回看窗口：播放位置
// 之前保留 n 个就绪块不淘汰（FFmpeg 常见回读：moov 重读、倍速回跳）。
func WithLookahead(n int) BufferOption {
	return func(b *RangeBuffer) {
		if n > 0 {
			b.lookahead = n
		}
	}
}

// WithKeepBehind 设置回看窗口（播放位置之前保留的就绪块数，默认 8）。
func WithKeepBehind(n int) BufferOption {
	return func(b *RangeBuffer) {
		if n >= 0 {
			b.keepBehind = n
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

	total          int64
	noRange        bool
	chunkSize      int64
	headChunkSize  int64 // 起播加速：开头块的大小（0=关闭）
	headChunkCount int   // 起播加速：开头用小块的数量
	lookahead      int
	chunks         []rchunk

	mu       sync.Mutex
	cond     *sync.Cond // 数据就绪 / 顺序流到达
	jobCond  *sync.Cond // 任务入队
	urgent   []int      // 播放指针紧急队列（绝对优先）
	jobs     []int      // 后台预取队列
	closed   bool

	loading    map[int]context.CancelFunc // 正在下载的块 idx -> 取消函数（供抢占）
	loadSeq    uint64                     // 自增下载序号
	playCursor int                        // 当前播放指针所在块（-1 表示未知）
	workers    int                        // 下载 worker 数量（判断是否有空闲 worker）

	buffered int64 // 已下载字节累计（含已被淘汰的部分，用于吞吐统计）

	// 内存回收：只有 [playCursor-keepBehind, playCursor+lookahead+keepBehind]
	// 窗口内的就绪块保留在内存，窗口外的 chunkReady 块淘汰（data 置空、回到
	// pending），seek 回退时由 markUrgent/ensureWindow 重新下载。4GB 长视频
	// 播放 1 小时的常驻内存上限 ≈ (lookahead+2*keepBehind)*chunkSize，与总时长无关。
	memCached int64 // 当前常驻内存中的缓存字节数（淘汰后减少）
	evicted   int64 // 累计淘汰块数（测试与观测用）
	keepBehind int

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
		url:        rawURL,
		chunkSize:  1 << 20, // 默认 1MB/段
		lookahead:  6,
		keepBehind: 8,
		seqBuf:     &bytes.Buffer{},
		loading:    make(map[int]context.CancelFunc),
		playCursor: -1,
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
	b.chunks = planChunksWithHead(total, b.chunkSize, b.headChunkSize, b.headChunkCount)

	if b.noRange {
		b.wg.Add(1)
		go b.seqWorker()
	} else {
		b.workers = threads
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

// evictFar 淘汰回看窗口之外的就绪块内存（调用方持锁）。
// 淘汰 = data 置空、回到 pending：seek 回退时 markUrgent/ensureWindow 会重新调度
// 下载。被淘汰的块绝不可能是 loading（状态判定保证），正在被读者拷贝的 data 有
// 局部引用兜底（GC 安全）。无 Range 降级流无法按偏移重取，不淘汰（顺序流天然只
// 增不减是已知限制，见 readAtSeq）。
func (b *RangeBuffer) evictFar(playIdx int) {
	if b.noRange || len(b.chunks) == 0 {
		return
	}
	lo := playIdx - b.keepBehind
	if lo < 0 {
		lo = 0
	}
	hi := playIdx + b.lookahead + b.keepBehind
	if hi > len(b.chunks)-1 {
		hi = len(b.chunks) - 1
	}
	freed := int64(0)
	count := int64(0)
	for i := range b.chunks {
		if i >= lo && i <= hi {
			continue
		}
		c := &b.chunks[i]
		if c.state != chunkReady {
			continue
		}
		freed += int64(len(c.data))
		count++
		c.data = nil
		c.state = chunkPending
		c.scheduled = false
		c.urgent = false
	}
	if freed > 0 {
		b.memCached -= freed
		b.evicted += count
		b.cond.Broadcast() // 等待这些块的读者会被唤醒并走重新下载路径
	}
}

// MemCached 返回当前常驻内存的缓存字节数（已扣除淘汰）。
func (b *RangeBuffer) MemCached() int64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.memCached
}

// EvictedChunks 返回累计淘汰的块数（测试观测用）。
func (b *RangeBuffer) EvictedChunks() int64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.evicted
}

// ensureWindow 调度 [center, center+lookahead] 内所有未调度块为"预取"（调用方持锁）。
// center 为播放指针所在块，窗口从它向前铺；紧急块由 markUrgent 单独提升。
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
			c.urgent = false
			b.jobs = append(b.jobs, i)
			added = true
		}
	}
	if added {
		b.jobCond.Broadcast()
	}
}

// markUrgent 把块提到紧急队列队首，绝对优先于所有预取块（调用方持锁）。
// 已 scheduled 或从预取队列摘除都无所谓——worker 取块时优先扫 urgent 队列，
// 且同一个块以 urgent 身份再次入队不会重复下载（worker 会跳过 ready/loading）。
func (b *RangeBuffer) markUrgent(idx int) {
	if idx < 0 || idx >= len(b.chunks) {
		return
	}
	c := &b.chunks[idx]
	if c.state == chunkReady || c.state == chunkLoading {
		return
	}
	if c.urgent {
		return // 已在紧急队列
	}
	c.urgent = true
	c.scheduled = true
	// 插到紧急队列最前：越靠近播放指针越优先。
	b.urgent = append([]int{idx}, b.urgent...)
	b.jobCond.Broadcast()
}

// nextJob 取下一个要下载的块：紧急队列优先（调用方持锁）。
func (b *RangeBuffer) nextJob() (int, bool) {
	if len(b.urgent) > 0 {
		idx := b.urgent[0]
		b.urgent = b.urgent[1:]
		return idx, true
	}
	if len(b.jobs) > 0 {
		idx := b.jobs[0]
		b.jobs = b.jobs[1:]
		return idx, false
	}
	return 0, false
}

// preemptForPlayback 在当前块被慢预取块占满 worker 时，取消离播放指针最远的
// loading 预取块，释放一个 worker 去服务紧急块（调用方持锁）。
// 只抢占"非紧急、且离播放指针较远"的块，避免打断正在服务播放位置的下载。
func (b *RangeBuffer) preemptForPlayback(playIdx int) {
	if len(b.urgent) == 0 || len(b.loading) == 0 {
		return
	}
	// 还有空闲 worker 时不必抢占：紧急块会被空闲 worker 从队首取走。
	if b.workers > 0 && len(b.loading) < b.workers {
		return
	}
	var victim int = -1
	var victimDist int = -1
	for idx, cancel := range b.loading {
		c := &b.chunks[idx]
		if c.urgent || idx == playIdx {
			continue
		}
		dist := idx - playIdx
		if dist < 0 {
			dist = -dist
		}
		if dist > victimDist {
			victimDist = dist
			victim = idx
		}
		_ = cancel
	}
	if victim < 0 {
		return
	}
	// 取消被选中的慢预取块；worker 会识别序号变化并回滚该块。
	if cancel := b.loading[victim]; cancel != nil {
		cancel()
	}
}

// worker 按"紧急 > 预取"顺序取块并行下载。
func (b *RangeBuffer) worker() {
	defer b.wg.Done()
	for {
		b.mu.Lock()
		for len(b.urgent) == 0 && len(b.jobs) == 0 && !b.closed {
			b.jobCond.Wait()
		}
		if b.closed {
			b.mu.Unlock()
			return
		}
		idx, wasUrgent := b.nextJob()
		c := &b.chunks[idx]
		if c.state == chunkReady || c.state == chunkLoading {
			b.mu.Unlock()
			continue
		}
		c.state = chunkLoading
		c.scheduled = false
		c.urgent = wasUrgent
		// 每次下载一个独立 context + 序号：被抢占取消时可识别，回滚该块而非判失败。
		b.loadSeq++
		seq := b.loadSeq
		c.loadingID = seq
		chunkCtx, cancel := context.WithCancel(b.ctx)
		b.loading[idx] = cancel
		b.mu.Unlock()

		// 失败重试：慢速/抖动源上单块请求可能超时或短暂 5xx，重试而非永久 failed。
		var data []byte
		var err error
		for attempt := 0; attempt < chunkMaxAttempts; attempt++ {
			if attempt > 0 {
				backoff := time.Duration(100<<uint(attempt-1)) * time.Millisecond
				select {
				case <-time.After(backoff):
				case <-chunkCtx.Done():
					data, err = nil, chunkCtx.Err()
					break
				}
			}
			data, err = b.fetchChunkWithCtx(chunkCtx, idx)
			if err == nil {
				break
			}
			// 被抢占取消：不再重试，回到主循环优先服务紧急块。
			if chunkCtx.Err() != nil {
				break
			}
		}
		cancel()

		b.mu.Lock()
		delete(b.loading, idx) // 仅删除本 worker 的条目（下标唯一，不会误删）
		if b.closed {
			b.mu.Unlock()
			return
		}
		cc := &b.chunks[idx]
		// 被抢占或被 Close 打断（序号已变/context 取消且非最后成功）：回滚为 pending。
		if cc.loadingID != seq || (chunkCtx.Err() != nil && err != nil) {
			cc.state = chunkPending
			cc.scheduled = false
			cc.urgent = false
			cc.data = nil
			cc.err = nil
			b.cond.Broadcast()
			b.mu.Unlock()
			continue
		}
		if err != nil {
			cc.state = chunkFailed
			cc.err = err
		} else {
			b.buffered += int64(len(data))
			b.memCached += int64(len(data))
			cc.state = chunkReady
			cc.data = data
			cc.err = nil
		}
		b.cond.Broadcast()
		b.mu.Unlock()
	}
}

// fetchChunkWithCtx 用给定 context 拉单块（抢占时取消该 context 即可中断）。
func (b *RangeBuffer) fetchChunkWithCtx(ctx context.Context, idx int) ([]byte, error) {
	c := b.chunks[idx]
	want := int(c.end - c.start + 1)
	reqCtx, timeoutCancel := context.WithTimeout(ctx, chunkTimeout(int64(want)))
	defer timeoutCancel()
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

// fetchChunk 拉单个块。服务端忽略 Range（返回 200）时读全量再切片兜底。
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
	// 块下标不能按 off/chunkSize 整除推算：启用 WithHeadChunkSize 时头部块
	// 大小与 chunkSize 不同（如 128KB 头块 + 1MB 常规块），整除会错位——
	// 读偏移恰好落在头块边界（如 128K）时算出错误的 first/last，拷贝区间
	// 为空 → ReadAt 返回 n=0，代理按"无数据"断流，ffmpeg 在头块末尾 EOF，
	// 表现为"状态在播放但画面全黑"。改为按块边界二分定位，对任意块计划成立。
	first := b.chunkIndexFor(off)
	if first >= len(b.chunks) {
		return 0, io.EOF
	}
	lastOff := off + int64(len(p)) - 1
	if lastOff >= b.total {
		lastOff = b.total - 1
	}
	last := b.chunkIndexFor(lastOff)

	// 播放指针前移：更新游标、把当前要读的块标为紧急（绝对优先），
	// 再从播放位置向前补预取窗口。
	b.mu.Lock()
	b.playCursor = first
	b.markUrgent(first)
	b.ensureWindow(first)
	b.evictFar(first) // 内存回收：淘汰远离播放位置的就绪块
	b.mu.Unlock()

	n := 0
	for idx := first; idx <= last; idx++ {
		b.mu.Lock()
		c := &b.chunks[idx]
		for c.state != chunkReady && c.state != chunkFailed && !b.closed {
			// 当前要读的块无条件置顶为紧急；即便它已随预取入队也要提升。
			b.markUrgent(idx)
			// 若所有 worker 都被"慢预取块"占满，取消离播放指针最远的预取块，
			// 腾出 worker 立刻服务播放块——播放进度绝不被后台预取拖住。
			b.preemptForPlayback(b.playCursor)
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

// chunkIndexFor 返回包含偏移 off 的块下标（块按 start 升序连续排列）。
// 头块（WithHeadChunkSize）大小与常规块不同，不能用 off/chunkSize 整除定位。
func (b *RangeBuffer) chunkIndexFor(off int64) int {
	return sort.Search(len(b.chunks), func(i int) bool {
		return b.chunks[i].end >= off
	})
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

// ReadyChunks 返回从块 0 开始、已连续就绪（chunkReady）的块数量。
// 起播水位用它判断：只有头部连续就绪，ffmpeg 顺序读才不会立刻撞上未下载块。
func (b *RangeBuffer) ReadyChunks() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	n := 0
	for i := range b.chunks {
		if b.chunks[i].state != chunkReady {
			break
		}
		n++
	}
	return n
}

// WaitWarm 等待前 want 个块连续就绪，最多等 timeout。返回实际连续就绪块数。
// 起播前调用，避免"缓冲还是空的就开始播放"导致 ffmpeg 一读就阻塞、画面卡顿。
// 超时后返回当前水位——慢源上宁可带少量缓冲先播，也不要无限等待。
// 失败块（chunkFailed）视为就绪（否则会一直等到一个坏块的重试超时）。
func (b *RangeBuffer) WaitWarm(want int, timeout time.Duration) int {
	if want < 0 {
		want = 0
	}
	if want > len(b.chunks) {
		want = len(b.chunks)
	}
	deadline := time.Now().Add(timeout)
	b.mu.Lock()
	defer b.mu.Unlock()
	for {
		// 无 Range 的降级流：seqWorker 不填 chunk state，改按已缓冲字节判断。
		if b.noRange {
			// 用 want 个标准块大小作为目标水位。
			target := int64(want) * b.chunkSize
			if b.buffered >= target || b.seqDone || b.seqErr != nil || b.closed || time.Now().After(deadline) {
				return int(b.buffered / b.chunkSize)
			}
			wake := time.AfterFunc(time.Until(deadline), func() {
				b.mu.Lock()
				b.cond.Broadcast()
				b.mu.Unlock()
			})
			b.cond.Wait()
			wake.Stop()
			continue
		}
		ready := 0
		for i := 0; i < want; i++ {
			s := b.chunks[i].state
			if s == chunkReady || s == chunkFailed {
				ready++
			} else {
				break
			}
		}
		if ready >= want || b.closed {
			return ready
		}
		remain := time.Until(deadline)
		if remain <= 0 {
			return ready
		}
		// 用定时唤醒避免永久阻塞：另起一次性 goroutine 在 deadline/心跳到达时 Broadcast。
		wake := time.AfterFunc(remain, func() {
			b.mu.Lock()
			b.cond.Broadcast()
			b.mu.Unlock()
		})
		b.cond.Wait()
		wake.Stop()
	}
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
