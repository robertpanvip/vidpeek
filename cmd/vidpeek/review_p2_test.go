package main

// 工程评审 P2 专项：RangeBuffer 并发随机偏移读取压力测试。
//
// 场景（评审原话）：FFmpeg 不一定永远按单一播放游标顺序读取——初始化阶段
// 会读文件头、同时读 MP4 尾部的 moov 元数据、随后 seek 回读其他位置。
// 单一 playCursor 代表所有读取请求的位置，不同位置的并发读取会互相改变
// 淘汰窗口。本测试用多 goroutine 并发随机偏移读，验证：
//  1. 数据正确性（淘汰-重下载路径在并发下不串块、不漏字节）；
//  2. 内存有界（淘汰持续发生，常驻不等于全量）；
//  3. 无死锁（全部读操作在有界时间内完成）。

import (
	"bytes"
	"io"
	"math/rand"
	"sync"
	"testing"
	"time"
)

func TestRangeBufferConcurrentRandomReads(t *testing.T) {
	const chunk = int64(256 << 10) // 256KB × 48 块 = 12MB
	data := testData(12 << 20)
	srv := newRangeServer(t, data, true)
	defer srv.Close()

	rb, err := NewRangeBuffer(srv.URL, 4,
		WithChunkSize(chunk), WithLookahead(2), WithKeepBehind(1))
	if err != nil {
		t.Fatal(err)
	}
	defer rb.Close()

	const readers = 6
	const readsPerReader = 120
	var wg sync.WaitGroup
	errCh := make(chan error, readers*readsPerReader)

	for g := 0; g < readers; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			rng := rand.New(rand.NewSource(int64(1000 + g))) // 固定种子：可复现
			p := make([]byte, 256<<10)
			for i := 0; i < readsPerReader; i++ {
				// 偏移分布模拟 ffmpeg：30% 头部（ftyp/moov 常驻读）、
				// 30% 尾部（moov 元数据）、40% 全文件均匀随机。
				var off int64
				switch rng.Intn(10) {
				case 0, 1, 2:
					off = rng.Int63n(64 << 10)
				case 3, 4, 5:
					off = int64(len(data)) - rng.Int63n(256<<10) - 1
				default:
					off = rng.Int63n(int64(len(data)) - 1)
				}
				n := 1024 + rng.Intn(128<<10)
				if off+int64(n) > int64(len(data)) {
					n = len(data) - int(off)
				}
				m, rerr := rb.ReadAt(p[:n], off)
				if rerr != nil && rerr != io.EOF {
					errCh <- rerr
					return
				}
				if m != n {
					errCh <- io.ErrUnexpectedEOF
					return
				}
				if !bytes.Equal(p[:m], data[off:off+int64(m)]) {
					errCh <- io.ErrShortWrite
					return
				}
			}
		}(g)
	}

	// 有界完成：并发淘汰/重下载若死锁，60s 兜底失败而非卡死 CI。
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(60 * time.Second):
		t.Fatal("并发随机读取未在有界时间内完成（疑似死锁）")
	}
	close(errCh)
	for e := range errCh {
		t.Fatalf("并发读错误: %v", e)
	}

	// 内存有界：窗口远小于全量，淘汰必须持续发生。
	if mem := rb.MemCached(); mem >= int64(len(data)) {
		t.Errorf("并发随机读后常驻内存应小于总大小: mem=%d total=%d", mem, len(data))
	}
	if rb.EvictedChunks() == 0 {
		t.Error("48 块内容 + 小窗口：并发游标下应发生淘汰")
	}
}
