package main

// 本地边下边播代理的端到端测试：验证 ffmpeg 视角的 HTTP Range 语义。

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strings"
	"testing"

	"github.com/robertpanvip/vidpeek/sniffer"
)

func httpGetRange(t *testing.T, url, rangeHdr string) (*http.Response, []byte) {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	if rangeHdr != "" {
		req.Header.Set("Range", rangeHdr)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	body, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		t.Fatalf("读 body: %v", err)
	}
	return resp, body
}

func TestStreamProxyRangeSemantics(t *testing.T) {
	data := testData(32 << 10)
	srv := newRangeServer(t, data, true)
	defer srv.Close()

	rb, err := NewRangeBuffer(srv.URL, 4, WithChunkSize(4096))
	if err != nil {
		t.Fatalf("NewRangeBuffer: %v", err)
	}
	px, err := NewStreamProxy(rb)
	if err != nil {
		t.Fatalf("NewStreamProxy: %v", err)
	}
	defer px.Close()

	// 不带 Range：200 + 全量。
	resp, body := httpGetRange(t, px.URL(), "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("无 Range 应 200, got %d", resp.StatusCode)
	}
	if resp.Header.Get("Accept-Ranges") != "bytes" {
		t.Fatal("应声明 Accept-Ranges: bytes")
	}
	if !bytes.Equal(body, data) {
		t.Fatalf("全量 GET 数据不一致: got %d bytes, want %d", len(body), len(data))
	}

	// 带 Range：206 + Content-Range + 精确切片。
	resp, body = httpGetRange(t, px.URL(), "bytes=1000-1999")
	if resp.StatusCode != http.StatusPartialContent {
		t.Fatalf("Range 应 206, got %d", resp.StatusCode)
	}
	if cr := resp.Header.Get("Content-Range"); cr != fmt.Sprintf("bytes 1000-1999/%d", len(data)) {
		t.Fatalf("Content-Range=%q", cr)
	}
	if !bytes.Equal(body, data[1000:2000]) {
		t.Fatal("Range 数据不一致")
	}

	// 后缀 Range：bytes=-100。
	resp, body = httpGetRange(t, px.URL(), "bytes=-100")
	if resp.StatusCode != http.StatusPartialContent {
		t.Fatalf("后缀 Range 应 206, got %d", resp.StatusCode)
	}
	if !bytes.Equal(body, data[len(data)-100:]) {
		t.Fatal("后缀 Range 数据不一致")
	}

	// 开口 Range：bytes=20000-（seek 到尾部一路读到 EOF）。
	resp, body = httpGetRange(t, px.URL(), "bytes=20000-")
	if resp.StatusCode != http.StatusPartialContent {
		t.Fatalf("开口 Range 应 206, got %d", resp.StatusCode)
	}
	if !bytes.Equal(body, data[20000:]) {
		t.Fatal("开口 Range 数据不一致")
	}

	// HEAD：只回元信息，不读数据。
	req, _ := http.NewRequest(http.MethodHead, px.URL(), nil)
	hresp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("HEAD: %v", err)
	}
	hb, _ := io.ReadAll(hresp.Body)
	hresp.Body.Close()
	if hresp.StatusCode != http.StatusOK || len(hb) != 0 {
		t.Fatalf("HEAD 应 200 空体, got %d / %d bytes", hresp.StatusCode, len(hb))
	}
	if hresp.Header.Get("Content-Length") != fmt.Sprint(len(data)) {
		t.Fatalf("HEAD Content-Length=%q", hresp.Header.Get("Content-Length"))
	}

	// 越界 Range：416。
	resp, _ = httpGetRange(t, px.URL(), fmt.Sprintf("bytes=%d-", len(data)+10))
	if resp.StatusCode != http.StatusRequestedRangeNotSatisfiable {
		t.Fatalf("越界 Range 应 416, got %d", resp.StatusCode)
	}
}

// TestStreamProxyFFprobe 用系统 ffprobe 真正探测代理 URL，验证 ffmpeg 链路可用。
// 无 ffprobe 时跳过（不制造假阳性）。
func TestStreamProxyFFprobe(t *testing.T) {
	bin, err := exec.LookPath("ffprobe")
	if err != nil {
		t.Skip("系统无 ffprobe，跳过集成探测")
	}
	data := testData(32 << 10)
	srv := newRangeServer(t, data, true)
	defer srv.Close()

	rb, err := NewRangeBuffer(srv.URL, 4, WithChunkSize(4096))
	if err != nil {
		t.Fatalf("NewRangeBuffer: %v", err)
	}
	px, err := NewStreamProxy(rb)
	if err != nil {
		t.Fatalf("NewStreamProxy: %v", err)
	}
	defer px.Close()

	// 注意：testData 不是合法视频容器，ffprobe 探测不到流。
	// 这里只验证 ffprobe 能连上代理、读取字节且不报网络错误。
	cmd := exec.Command(bin, "-v", "error", "-show_entries", "format=size", "-of", "default=nw=1:nk=1", px.URL())
	out, err := cmd.CombinedOutput()
	if err != nil {
		// 非法容器会让 ffprobe 返回非零，但不能是网络层错误。
		msg := strings.ToLower(string(out))
		if strings.Contains(msg, "connection") || strings.Contains(msg, "protocol") || strings.Contains(msg, "404") {
			t.Fatalf("ffprobe 连代理失败: %v | %s", err, out)
		}
	}
}

// TestGlobalCookieReachesStreamProxy 验证全局 Cookie 贯通到播放缓冲代理：
// 源服务器要求特定 Cookie，否则拒绝；设置全局 Cookie 后 StartStreamProxy 应能建立并读到数据。
func TestGlobalCookieReachesStreamProxy(t *testing.T) {
	sniffer.ClearGlobalHeaders()
	defer sniffer.ClearGlobalHeaders()
	sniffer.SetCookie("session=need-this")

	data := testData(32 << 10)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Cookie") != "session=need-this" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Accept-Ranges", "bytes")
		start, end, ok := parseReqRange(r.Header.Get("Range"), int64(len(data)))
		if r.Method == http.MethodHead || r.Header.Get("Range") == "" {
			w.Header().Set("Content-Length", fmt.Sprint(len(data)))
			return
		}
		if !ok {
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
			return
		}
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(data)))
		w.Header().Set("Content-Length", fmt.Sprint(end-start+1))
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(data[start : end+1])
	}))
	defer srv.Close()

	proxyURL, proxyErr := StartStreamProxy(srv.URL, 2)
	if proxyErr != nil || proxyURL == "" {
		t.Fatalf("带全局 Cookie 时 StartStreamProxy 不应失败: %v", proxyErr)
	}
	defer CloseStreamProxy()

	resp, body := httpGetRange(t, proxyURL, "")
	if resp.StatusCode != http.StatusOK || !bytes.Equal(body, data) {
		t.Fatalf("代理读回数据不一致: status=%d len=%d", resp.StatusCode, len(body))
	}
}
