package main

// 剧集列表滚动/切集回归：
//  1) 右侧栏必须是 overflow:auto 滚动容器，且大量剧集 chip 在其子树内——
//     否则剧集多时内容被挤出窗口且无法滚动（曾用 height:100% 列表吃满空间）。
//  2) 切集走 StartEpisodePlayback 立即用流式代理起播，不再走全量下载等待；
//     直链切集后 videoSrc/playing 应被回投。

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/robertpanvip/gox-core/runtime/scene"
	"github.com/robertpanvip/gox-core/runtime/signal"
	"github.com/robertpanvip/vidpeek/sniffer"
)

func TestEpisodesInsideScrollableRightPanel(t *testing.T) {
	// 注入 131 集，构建 App 场景树。
	if err := signal.Safe(func() {
		episodes(make([]sniffer.Episode, 131))
		currentEp(0)
		candidates([]sniffer.Entry{})
	}); err != nil {
		// 无 UI runtime 时 signal.Safe 不执行；直接写 signal（GX signal 无参读/带参写）。
		episodes(make([]sniffer.Episode, 131))
		currentEp(0)
		candidates([]sniffer.Entry{})
	}
	inst := App(scene.Props{})
	root := inst.Root()

	// 安全遍历（overflow 属性可能非 string）
	var scrollNodes []*scene.Node
	var walk2 func(*scene.Node)
	walk2 = func(n *scene.Node) {
		if v, ok := n.Props["overflow"].(string); ok && strings.EqualFold(v, "auto") {
			scrollNodes = append(scrollNodes, n)
		}
		for _, c := range n.Children {
			walk2(c)
		}
	}
	walk2(root)
	if len(scrollNodes) == 0 {
		t.Fatal("右侧栏应是 overflow:auto 滚动容器（否则剧集多时无法滚动）")
	}

	// 统计滚动容器子树内的 gx-role=button 节点（剧集 chip + 按钮等），
	// 至少要有与集数相称的数量，证明剧集在滚动容器内部而非被挤到窗口外。
	panel := scrollNodes[0]
	buttons := 0
	var countBtns func(*scene.Node)
	countBtns = func(n *scene.Node) {
		if v, ok := n.Props["gx-role"].(string); ok && v == "button" {
			buttons++
		}
		for _, c := range n.Children {
			countBtns(c)
		}
	}
	countBtns(panel)
	if buttons < 131 {
		t.Fatalf("滚动容器内按钮数 %d < 剧集数 131，剧集可能不在滚动容器内", buttons)
	}
	t.Logf("overflow:auto 容器数=%d，容器内按钮数=%d", len(scrollNodes), buttons)

	// 收尾：清空剧集全局态。App 渲染留下的 <For> 结构 effect 会订阅 episodes，
	// 131 个 chip 的响应式订阅若不清空，后续任何测试的 signal 写入都会驱动
	// 它们重算——多 goroutine 下是 fatal: concurrent map writes 的温床。
	episodes(make([]sniffer.Episode, 0))
	currentEp(0)
	candidates([]sniffer.Entry{})
}

func TestStartEpisodePlaybackSetsVideoSrc(t *testing.T) {
	// 队列化 UI 投递器：回投只入队、由测试主 goroutine 执行。旧实现 SyncPoster
	// 让回投在起播 goroutine 上内联执行——与本测试主 goroutine 及全局响应式
	// 图（此前 App 渲染留下的 131 个剧集 chip effect）并发，-race 实锤
	// 数据竞争，非 race 下还会间歇性 fatal error: concurrent map writes。
	q := make(chan func(), 64)
	old := signal.SetUIPost(func(fn func()) bool { q <- fn; return true })
	defer signal.SetUIPost(old)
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

	// 本地服务提供 Range 能力，模拟直链；验证切集后立即回投 videoSrc + playing。
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data := []byte("0123456789abcdef0123456789abcdef")
		if r.Header.Get("Range") != "" {
			w.Header().Set("Content-Range", "bytes 0-31/32")
			w.Header().Set("Accept-Ranges", "bytes")
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write(data)
			return
		}
		w.Header().Set("Accept-Ranges", "bytes")
		_, _ = w.Write(data)
	}))
	defer srv.Close()
	drain()
	videoSrc("")
	playing(false)
	StartEpisodePlayback(srv.URL+"/v.mp4", "mp4", 2)
	deadline := time.Now().Add(6 * time.Second)
	for time.Now().Before(deadline) {
		drain()
		src := videoSrc()
		pl := playing()
		if src != "" && pl {
			t.Logf("切集即时起播 OK: src=%s playing=%v", src, pl)
			// 收尾：清空剧集全局态，避免 131 个 chip 的响应式订阅在后续
			// 测试的每次 signal 写入时被重复驱动（并发效应图的竞态温床）。
			episodes(make([]sniffer.Episode, 0))
			currentEp(0)
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("StartEpisodePlayback 未在 6s 内回投 videoSrc + playing")
}
