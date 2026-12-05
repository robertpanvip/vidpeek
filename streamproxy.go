package main

// streamproxy.go —— 把 RangeBuffer 暴露为本地 HTTP 流服务。
//
// ffmpeg（Rust 后端 video.rs）只认 src 路径：给它一个 http://127.0.0.1:<port>/video
// 即可。本代理完整实现 ffmpeg 依赖的 Range 语义：
//   - 无 Range：200 + 全量；
//   - Range: bytes=N-M / N- / -N：206 + Content-Range + 精确切片；
//   - 越界：416 + Content-Range: bytes */TOTAL；
//   - HEAD：只回元信息；
// 数据来自 RangeBuffer.ReadAt（多段并行缓冲），ffmpeg 拖动进度条时按新偏移
// 发 Range，代理即时从缓冲/新拉段返回，实现真正的多段缓冲播放。

import (
	"fmt"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// StreamProxy 是绑定在 127.0.0.1 随机端口的本地流代理。
type StreamProxy struct {
	buffer *RangeBuffer
	server *http.Server
	ln     net.Listener
	url    string
}

// NewStreamProxy 启动代理，返回可交给 <video src> 的本地 URL。
func NewStreamProxy(buffer *RangeBuffer) (*StreamProxy, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("本地代理监听失败: %w", err)
	}
	p := &StreamProxy{buffer: buffer, ln: ln}
	p.server = &http.Server{
		Handler:           http.HandlerFunc(p.serve),
		ReadHeaderTimeout: 10 * time.Second,
	}
	p.url = fmt.Sprintf("http://%s/video", ln.Addr().String())
	go func() {
		_ = p.server.Serve(ln)
	}()
	return p, nil
}

func (p *StreamProxy) URL() string { return p.url }

// parseReqRange 解析 HTTP Range 头，返回 [start,end] 含端点；total<=0 视为无效。
func parseReqRange(hdr string, total int64) (start, end int64, ok bool) {
	if total <= 0 {
		return 0, 0, false
	}
	hdr = strings.TrimSpace(hdr)
	if hdr == "" {
		return 0, total - 1, true
	}
	if !strings.HasPrefix(hdr, "bytes=") {
		return 0, 0, false
	}
	spec := strings.TrimPrefix(hdr, "bytes=")
	if idx := strings.IndexByte(spec, ','); idx >= 0 {
		spec = spec[:idx] // 多段请求只取第一段，够用
	}
	parts := strings.SplitN(spec, "-", 2)
	if len(parts) != 2 {
		return 0, 0, false
	}
	if parts[0] == "" {
		// suffix: bytes=-N
		n, err := strconv.ParseInt(parts[1], 10, 64)
		if err != nil || n <= 0 {
			return 0, 0, false
		}
		if n > total {
			n = total
		}
		return total - n, total - 1, true
	}
	start, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil || start < 0 || start >= total {
		return 0, 0, false
	}
	end = total - 1
	if parts[1] != "" {
		e, err := strconv.ParseInt(parts[1], 10, 64)
		if err != nil || e < start {
			return 0, 0, false
		}
		if e < end {
			end = e
		}
	}
	return start, end, true
}

// Close 关闭代理与底层缓冲；可重复调用（http.Server.Close 幂等，buffer.Close 有 once）。
func (p *StreamProxy) Close() {
	_ = p.server.Close()
	p.buffer.Close()
}

func (p *StreamProxy) serve(w http.ResponseWriter, r *http.Request) {
	total := p.buffer.Size()
	w.Header().Set("Accept-Ranges", "bytes")
	w.Header().Set("Content-Type", "video/mp4")

	if total <= 0 {
		http.Error(w, "未知媒体大小", http.StatusInternalServerError)
		return
	}

	hdr := r.Header.Get("Range")
	if hdr == "" {
		w.Header().Set("Content-Length", strconv.FormatInt(total, 10))
		w.WriteHeader(http.StatusOK)
		if r.Method == http.MethodHead {
			return
		}
		p.copyRange(w, 0, total-1)
		return
	}

	start, end, ok := parseReqRange(hdr, total)
	if !ok {
		w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", total))
		w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
		return
	}
	w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, total))
	w.Header().Set("Content-Length", strconv.FormatInt(end-start+1, 10))
	w.WriteHeader(http.StatusPartialContent)
	if r.Method == http.MethodHead {
		return
	}
	p.copyRange(w, start, end)
}

// copyRange 从缓冲读取 [start,end] 写入响应，遇到读错误停止。
func (p *StreamProxy) copyRange(w http.ResponseWriter, start, end int64) {
	buf := make([]byte, 64<<10)
	pos := start
	for pos <= end {
		want := int64(len(buf))
		if remain := end - pos + 1; remain < want {
			want = remain
		}
		n, err := p.buffer.ReadAt(buf[:want], pos)
		if n > 0 {
			if _, werr := w.Write(buf[:n]); werr != nil {
				return // 客户端断开
			}
			pos += int64(n)
		}
		if err != nil || n == 0 {
			return
		}
	}
}
