package main

// 限速源下的起播水位验证：模拟慢网络，证明 WaitWarm 能让头部连续块先就绪，
// 再交给 ffmpeg 顺序读，避免起播瞬间撞上未下载块导致的卡顿。

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// throttledRangeServer 在标准 Range 文件服务外面套一层节流：
// 每 4KB 写入后按速率 sleep，模拟慢速 CDN。返回服务器与请求计数。
func throttledRangeServer(data []byte, bytesPerSec int) (*httptest.Server, *int32) {
	var reqs int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&reqs, 1)
		// HEAD 只回元信息，不限速写 body（probe 靠它拿 Content-Length + Accept-Ranges）。
		if r.Method == http.MethodHead {
			w.Header().Set("Accept-Ranges", "bytes")
			w.Header().Set("Content-Length", strconv.Itoa(len(data)))
			w.WriteHeader(http.StatusOK)
			return
		}
		start, end := int64(0), int64(len(data)-1)
		status := http.StatusOK
		if rng := r.Header.Get("Range"); rng != "" {
			spec := strings.TrimPrefix(rng, "bytes=")
			parts := strings.SplitN(spec, "-", 2)
			if len(parts) == 2 {
				s, e1 := int64(0), int64(len(data)-1)
				if parts[0] != "" {
					s, _ = strconv.ParseInt(parts[0], 10, 64)
				}
				if parts[1] != "" {
					e1, _ = strconv.ParseInt(parts[1], 10, 64)
				}
				if s >= 0 && s <= e1 && e1 < int64(len(data)) {
					start, end, status = s, e1, http.StatusPartialContent
				}
			}
		}
		w.Header().Set("Accept-Ranges", "bytes")
		w.Header().Set("Content-Length", strconv.FormatInt(end-start+1, 10))
		if status == http.StatusPartialContent {
			w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(data)))
		}
		w.WriteHeader(status)
		const step = 4096
		budget := time.Duration(float64(step) / float64(bytesPerSec) * float64(time.Second))
		for pos := start; pos <= end; {
			n := int64(step)
			if pos+n-1 > end {
				n = end - pos + 1
			}
			_, _ = w.Write(data[pos : pos+n])
			pos += n
			if budget > 0 {
				time.Sleep(budget)
			}
		}
	}))
	return srv, &reqs
}

// throttledSharedServer 所有连接共享一个带宽预算（令牌桶），更贴近真实网络：
// 多线程预取不会叠加带宽。低带宽下能真正复现"下载跟不上播放"的欠载卡顿。
func throttledSharedServer(data []byte, totalBytesPerSec int) (*httptest.Server, *int32) {
	var reqs int32
	var mu sync.Mutex
	var credit float64
	var last = time.Now()
	consume := func(n int64) {
		mu.Lock()
		now := time.Now()
		credit += now.Sub(last).Seconds() * float64(totalBytesPerSec)
		last = now
		if credit < float64(n) {
			wait := (float64(n) - credit) / float64(totalBytesPerSec)
			mu.Unlock()
			time.Sleep(time.Duration(wait * float64(time.Second)))
			mu.Lock()
			last = time.Now()
			credit = 0
		} else {
			credit -= float64(n)
		}
		mu.Unlock()
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&reqs, 1)
		if r.Method == http.MethodHead {
			w.Header().Set("Accept-Ranges", "bytes")
			w.Header().Set("Content-Length", strconv.Itoa(len(data)))
			w.WriteHeader(http.StatusOK)
			return
		}
		start, end := int64(0), int64(len(data)-1)
		status := http.StatusOK
		if rng := r.Header.Get("Range"); rng != "" {
			spec := strings.TrimPrefix(rng, "bytes=")
			parts := strings.SplitN(spec, "-", 2)
			if len(parts) == 2 {
				s, e1 := int64(0), int64(len(data)-1)
				if parts[0] != "" {
					s, _ = strconv.ParseInt(parts[0], 10, 64)
				}
				if parts[1] != "" {
					e1, _ = strconv.ParseInt(parts[1], 10, 64)
				}
				if s >= 0 && s <= e1 && e1 < int64(len(data)) {
					start, end, status = s, e1, http.StatusPartialContent
				}
			}
		}
		w.Header().Set("Accept-Ranges", "bytes")
		w.Header().Set("Content-Length", strconv.FormatInt(end-start+1, 10))
		if status == http.StatusPartialContent {
			w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(data)))
		}
		w.WriteHeader(status)
		const step = 4096
		for pos := start; pos <= end; {
			n := int64(step)
			if pos+n-1 > end {
				n = end - pos + 1
			}
			consume(n)
			_, _ = w.Write(data[pos : pos+n])
			pos += n
		}
	}))
	return srv, &reqs
}

// TestWaitWarmUnderThrottle 是本次修复的核心回归测试：
// 慢源（~512KB/s）+ 256KB 块，未预热时前几块不会立刻就绪；
// WaitWarm 应等到头部连续 3 块 ready 才返回，保证起播有缓冲水位。
func TestWaitWarmUnderThrottle(t *testing.T) {
	const chunk = 256 << 10
	data := make([]byte, 8<<20)
	for i := range data {
		data[i] = byte(i * 31)
	}
	srv, reqs := throttledRangeServer(data, 512<<10)
	defer srv.Close()

	rb, err := NewRangeBuffer(srv.URL, 4, WithChunkSize(chunk), WithLookahead(8))
	if err != nil {
		t.Fatalf("NewRangeBuffer: %v", err)
	}
	defer rb.Close()

	got := rb.WaitWarm(3, 8*time.Second)
	if got < 3 {
		t.Fatalf("WaitWarm 未攒够水位: got=%d want=3", got)
	}
	if ready := rb.ReadyChunks(); ready < 3 {
		t.Fatalf("ReadyChunks 与 WaitWarm 不一致: %d", ready)
	}
	if atomic.LoadInt32(reqs) < 3 {
		t.Fatalf("并发下载未发生: reqs=%d", atomic.LoadInt32(reqs))
	}

	// 攒够水位后，顺序读前 3 块应立即可用（纯内存拷贝，不再阻塞等待下载）。
	buf := make([]byte, chunk)
	t0 := time.Now()
	for i := 0; i < 3; i++ {
		n, err := rb.ReadAt(buf, int64(i)*chunk)
		if err != nil || n != chunk {
			t.Fatalf("ReadAt 块 %d: n=%d err=%v", i, n, err)
		}
	}
	elapsed := time.Since(t0)
	// 已就绪数据读 3×256KB 应远小于限速下载耗时（~1.5s）。
	if elapsed > 400*time.Millisecond {
		t.Fatalf("预热后顺序读仍被阻塞: %v（>400ms 说明撞上未下载块）", elapsed)
	}
	t.Logf("OK: 水位=%d, 并发请求=%d, 预热后读3块耗时=%v", got, atomic.LoadInt32(reqs), elapsed)
}
