package main

// 端到端集成测试：本地 HTTP 服务提供「含 <video> 的页面 + 可被 Range 分块的文件」，
// 走真实的 ParsePage → DestFor → StartFetch 链路，验证「解析 → 多线程下载 → 落盘」。

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/robertpanvip/vidpeek/sniffer"
)

func makePayload(n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(i%251) + 1
	}
	return b
}

// rangeHandler 支持 HTTP Range（下载引擎多线程分块的前提）。
func rangeHandler(data []byte) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/watch" {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			fmt.Fprintf(w, `<html><body><video src="/movie.mp4" controls></video></body></html>`)
			return
		}
		if r.URL.Path != "/movie.mp4" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "video/mp4")
		w.Header().Set("Accept-Ranges", "bytes")
		start, end := 0, len(data)-1
		if rng := r.Header.Get("Range"); rng != "" {
			var s, e int
			if _, err := fmt.Sscanf(rng, "bytes=%d-%d", &s, &e); err == nil {
				start, end = s, e
			}
		}
		if start < 0 {
			start = 0
		}
		if end >= len(data) {
			end = len(data) - 1
		}
		if start > end {
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
			return
		}
		chunk := data[start : end+1]
		if start > 0 || end < len(data)-1 {
			w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(data)))
			w.WriteHeader(http.StatusPartialContent)
		} else {
			w.WriteHeader(http.StatusOK)
		}
		_, _ = w.Write(chunk)
	}
}

func TestEndToEndParseAndDownload(t *testing.T) {
	payload := makePayload(3 << 20) // 3 MiB，足够触发多线程分块
	srv := httptest.NewServer(rangeHandler(payload))
	defer srv.Close()

	// 1) 解析页面里的 <video src>
	entries, err := ParsePage(srv.URL + "/watch")
	if err != nil {
		t.Fatalf("ParsePage 失败: %v", err)
	}
	if len(entries) != 1 || entries[0].URL != srv.URL+"/movie.mp4" {
		t.Fatalf("解析结果错误: %+v", entries)
	}
	if entries[0].Format != "mp4" {
		t.Errorf("格式应为 mp4, got %s", entries[0].Format)
	}

	// 2) 多线程下载到本地临时目录
	dir := t.TempDir()
	t.Setenv("GX_DOWNLOAD_DIR", dir)
	dest := DestFor(entries[0].URL)
	if filepath.Dir(dest) != dir {
		t.Fatalf("DestFor 未使用自定义目录: %s", dest)
	}

	var mu sync.Mutex
	var states []string
	done := make(chan struct{})
	timeout := time.After(30 * time.Second)

	StartFetch(entries[0].URL, dest, 8, func(p FetchProgress) {
		if p.State == "done" || p.State == "error" {
			mu.Lock()
			states = append(states, p.State)
			mu.Unlock()
			select {
			case <-done:
			default:
				close(done)
			}
		}
	})

	select {
	case <-done:
	case <-timeout:
		t.Fatal("下载超时")
	}

	mu.Lock()
	last := states[len(states)-1]
	mu.Unlock()
	if last != "done" {
		t.Fatalf("下载终态应为 done, got %s (states=%v)", last, states)
	}

	got, err := os.ReadFile(dest)
	if err != nil {
		t.Fatalf("读取下载文件失败: %v", err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("下载内容与源文件不一致: got %d bytes, want %d", len(got), len(payload))
	}
	// 清理：.part 元数据应已提交删除
	if _, err := os.Stat(dest + ".part"); !os.IsNotExist(err) {
		t.Errorf(".part 临时文件应已清理: %v", err)
	}
	_ = io.Discard
	t.Logf("端到端通过：解析 %d 个源，8 线程下载 %d 字节，落盘 %s", len(entries), len(got), dest)
}

// TestGlobalCookieReachesDownload 验证全局 Cookie 贯通到多线程下载链路。
func TestGlobalCookieReachesDownload(t *testing.T) {
	sniffer.ClearGlobalHeaders()
	defer sniffer.ClearGlobalHeaders()
	sniffer.SetCookie("dl=required")

	data := makePayload(200 << 10)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Cookie") != "dl=required" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Accept-Ranges", "bytes")
		start, end := 0, len(data)-1
		if rng := r.Header.Get("Range"); rng != "" {
			var s, e int
			if _, err := fmt.Sscanf(rng, "bytes=%d-%d", &s, &e); err == nil {
				start, end = s, e
			}
		}
		if end >= len(data) {
			end = len(data) - 1
		}
		if start > end {
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
			return
		}
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(data)))
		w.Header().Set("Content-Length", fmt.Sprint(end-start+1))
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(data[start : end+1])
	}))
	defer srv.Close()

	dest := filepath.Join(t.TempDir(), "out.mp4")
	done := make(chan string, 8)
	StartFetch(srv.URL+"/movie.mp4", dest, 4, func(p FetchProgress) {
		if p.State == "done" || p.State == "error" {
			select {
			case done <- p.State:
			default:
			}
		}
	})
	select {
	case state := <-done:
		if state != "done" {
			t.Fatalf("下载状态=%s（全局 Cookie 未贯通到下载？）", state)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("下载超时")
	}
	got, err := os.ReadFile(dest)
	if err != nil || !bytes.Equal(got, data) {
		t.Fatalf("落盘数据不一致: err=%v len=%d", err, len(got))
	}
}
