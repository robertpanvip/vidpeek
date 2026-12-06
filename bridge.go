package main

// bridge.go —— VidPeek 的手写 Go 装配与能力桥。
//
// GX（main.gx）负责界面与响应式状态；本文件负责：
//  1. Rust 后端装配（窗口 + 输入接线 + 唯一主循环），与 gox/examples/desktop-demo 同构；
//  2. 把纯 Go 的 sniffer / download 引擎暴露给 GX（GX 通过小写 selector 调用，
//     编译器自动还原大小写：parsePage → ParsePage、destFor → DestFor…）；
//  3. 下载进度经回调回投，GX 侧用 Signal.safe 投递到 UI 线程；
//  4. 离屏模式（-offscreen）产出真实场景树的截图，供设计验证。
//
// 为什么下载不走 <downloader> 组件：App 的 configureDownloads 只在建树时按
// 当时的 Props 登记一次，而本应用的 URL 是用户运行时粘贴/解析出来的动态值。
// 直接驱动 runtime/download 引擎并用回调回投，才能覆盖「解析 → 选源 → 下载」
// 的运行时链路；引擎与 downloader 组件共用同一套多线程 Range 分块与断点续传。

import (
	"encoding/json"
	"flag"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	rb "github.com/gox-projects/gox-backend/rust/go"
	app "github.com/robertpanvip/gox-core/runtime/app"
	"github.com/robertpanvip/gox-core/runtime/download"
	"github.com/robertpanvip/gox-core/runtime/probe"
	scene "github.com/robertpanvip/gox-core/runtime/scene"
	"github.com/robertpanvip/gox-core/runtime/signal"
	"github.com/robertpanvip/gox-core/widgets"

	"github.com/robertpanvip/vidpeek/sniffer"
)

// ---- 下载/解析桥类型（GX 以小写访问：p.percent → p.Percent）----

// FetchProgress 是一次下载的状态快照，回投给 GX 更新 signal。
type FetchProgress struct {
	Percent   float64
	Speed     string
	LoadedText string
	State     string // running / paused / done / error / canceled
	ErrMsg    string
}

// ---- 解析 ----

// ParsePage 解析页面 URL 中的视频源。
// 多策略后台自动串联：直链 → 页面标签/内联 → 结构化数据(JSON-LD/og:video/播放列表)
// → 苹果CMS加密 → HLS/DASH 清单 →（全部失败才）内嵌浏览器渲染兜底。
// 浏览器仅在纯 HTTP 全部失败时启用，绝大多数站点不用启动 WebView2/无头浏览器。
func ParsePage(pageURL string) ([]sniffer.Entry, error) {
	res, err := sniffer.FetchWithTrace(pageURL, sniffer.Options{Timeout: 12 * time.Second, Browser: true})
	return res.Entries, err
}

// ParsePageTraced 与 ParsePage 相同，但返回命中追踪（供 UI 展示用哪种方式解析）。
func ParsePageTraced(pageURL string) (sniffer.ParseResult, error) {
	return sniffer.FetchWithTrace(pageURL, sniffer.Options{Timeout: 12 * time.Second, Browser: true})
}

// EmptyEntries 供 GX 声明 sig 的空切片初值。
func EmptyEntries() []sniffer.Entry { return []sniffer.Entry{} }

// ---- Chrome Cookie 自动同步 ----

// SyncChromeCookiesAsync 在后台从本机 Chrome/Edge/Chromium 读取当前页面域名的 Cookie，
// 命中后注入全局 Header（贯通解析/下载/缓冲/HLS/DASH），回投状态给 UI。
// 解析页面时自动调用；也支持用户手动触发。任何失败都安全降级，不影响主流程。
func SyncChromeCookiesAsync(raw string) {
	go func() {
		res, err := sniffer.SyncChromeCookies(raw)
		msg := ""
		if err != nil {
			msg = "Cookie 同步失败：" + err.Error()
		} else {
			msg = fmt.Sprintf("已从 Chrome 同步 %d 个 Cookie（%s）", res.Count, res.Domain)
			if res.Count == 0 && len(res.Warnings) > 0 {
				msg = "Chrome Cookie：" + res.Warnings[0]
			} else if len(res.Warnings) > 0 {
				msg += " · " + res.Warnings[0]
			}
		}
		_ = signal.Safe(func() {
			cookieMsg(msg)
			cookieCount(res.Count)
		})
	}()
}

// EmptyWarnings 供 GX 声明 sig 的空切片初值（预留给 Cookie 警告展示）。
func EmptyWarnings() []string { return []string{} }

// ParseTitleAsync 抓页面提取剧名（电视剧/视频名称），异步回投 mediaTitle signal。
// 保留给 GX/测试单独调用；正常解析流程已由 ParseAsync 复用同一份 HTML 提取剧名，
// 不再单独抓页面。
func ParseTitleAsync(raw string) {
	go func() {
		title := fetchTitleFallback(raw)
		if title == "" {
			return
		}
		_ = signal.Safe(func() { mediaTitle(title) })
	}()
}

// fetchTitleFallback 直链/浏览器解析（无 HTML body）时单独抓一次页面提取剧名。
func fetchTitleFallback(raw string) string {
	title, err := sniffer.FetchTitle(raw, sniffer.Options{Timeout: 12 * time.Second})
	if err != nil {
		return ""
	}
	return title
}

// ParseAsync 在后台解析页面，解析完把结果写回 GX 声明的包级 signal（同一 package）。
// signal.Safe 把写操作投递到 UI 线程，满足单线程响应式要求。
func ParseAsync(raw string) {
	parsing(true)
	parseMsg("正在解析…")
	parseErr("")
	go func() {
		// 先同步本机 Chrome Cookie（本地 SQLite 读取，通常几十毫秒），
		// 确保后续 sniffer/下载请求都带上登录态；再开始解析。
		cookieResult, cookieErr := sniffer.SyncChromeCookies(raw)
		cookieMsgText := ""
		if cookieErr != nil {
			cookieMsgText = "Cookie 同步失败：" + cookieErr.Error()
		} else {
			cookieMsgText = fmt.Sprintf("已从 Chrome 同步 %d 个 Cookie（%s）", cookieResult.Count, cookieResult.Domain)
			if cookieResult.Count == 0 && len(cookieResult.Warnings) > 0 {
				cookieMsgText = "Chrome Cookie：" + cookieResult.Warnings[0]
			} else if len(cookieResult.Warnings) > 0 {
				cookieMsgText += " · " + cookieResult.Warnings[0]
			}
		}
		_ = signal.Safe(func() {
			cookieMsg(cookieMsgText)
			cookieCount(cookieResult.Count)
		})

		result, err := ParsePageTraced(raw)
		entries := result.Entries

		// 剧集与剧名复用解析时已抓到的同一份 HTML，避免为它们各抓一遍页面
		// （这是「解析等待久」的主因：同一 URL 三次网络往返）。
		// 直链/浏览器策略下 Body 为空，才回退到独立抓取。
		var eps []sniffer.Episode
		var epTitle string
		if len(result.Body) > 0 {
			base := result.FinalURL
			if base == "" {
				base = raw
			}
			eps = sniffer.ExtractEpisodes(string(result.Body), base)
			epTitle = sniffer.ExtractPageTitle(string(result.Body))
		} else {
			epTitle = fetchTitleFallback(raw)
		}

		_ = signal.Safe(func() {
			// 剧集/剧名是增强数据：解析失败也可能可用，且不影响主流程。
			if len(eps) > 0 {
				episodes(eps)
				currentEp(0)
			}
			if epTitle != "" {
				mediaTitle(epTitle)
			}
			parsing(false)
			if err != nil {
				parseErr(err.Error())
				parseMsg("解析失败")
				parseBy("")
				return
			}
			if len(entries) == 0 {
				candidates(entries)
				parseMsg("未发现可下载的视频，试试直接粘贴 .mp4 链接")
				parseBy("")
				return
			}
			candidates(entries)
			selectedURL(entries[0].URL)
			selectedLabel(entries[0].Label)
			selectedFmt(strings.ToUpper(entries[0].Format))
			cacheKind(entries[0].Format)
			// 展示命中方式：如 "苹果CMS加密 · 找到 1 个视频源"。
			by := sniffer.ResolverLabel(result.Resolver)
			parseBy(by)
			parseMsg(fmt.Sprintf("找到 %d 个视频源", len(entries)))
		})
	}()
}

// EmptyEpisodes 供 GX 声明剧集 signal 的空切片初值。
func EmptyEpisodes() []sniffer.Episode { return []sniffer.Episode{} }

// EpisodeIndices 返回 0..n-1 的索引切片，供 GX <For> 渲染剧集网格
// （GX 不支持 C 风格 for 循环，只能遍历集合）。
func EpisodeIndices(n int) []int {
	out := make([]int, n)
	for i := range out {
		out[i] = i
	}
	return out
}

// FetchEpisodes 暴露剧集解析给同 package 的测试/GX 调用。
func FetchEpisodes(raw string) ([]sniffer.Episode, error) {
	return sniffer.FetchEpisodes(raw, sniffer.Options{Timeout: 12 * time.Second})
}

// ParseEpisodesAsync 抓页面解析剧集列表（上一集/下一集导航用），回投 episodes signal。
// 解析失败不覆盖已有列表——剧集是增强能力，不影响主流程。
func ParseEpisodesAsync(raw string) {
	go func() {
		eps, err := sniffer.FetchEpisodes(raw, sniffer.Options{Timeout: 12 * time.Second})
		_ = signal.Safe(func() {
			if err != nil || len(eps) == 0 {
				return
			}
			episodes(eps)
			currentEp(0)
		})
	}()
}

// SelectEpisodeAsync 选中一集。直链直接用；剧集页则抓该页提取视频源（优先 m3u8）
// 再回投。epTitle 展示在舞台，idx 用于上一集/下一集定位。
func SelectEpisodeAsync(ep sniffer.Episode, idx int) {
	CloseStreamProxy() // 切集：释放上一集的多段缓冲
	_ = signal.Safe(func() {
		currentEp(idx)
		epTitle(ep.Title)
		videoSrc("")
		dlState("idle")
		dlPercent(0)
		dlErr("")
		playing(false)
	})
	if ep.IsDirect {
		_ = signal.Safe(func() {
			selectedURL(ep.URL)
			selectedLabel(ep.Title)
			selectedFmt(strings.ToUpper(ep.Format))
			cacheKind(ep.Format)
			parseMsg(fmt.Sprintf("第 %d 集 · 直链", idx+1))
		})
		_ = signal.Safe(doCache)
		return
	}
	go func() {
		entries, err := ParsePage(ep.URL)
		_ = signal.Safe(func() {
			if err != nil || len(entries) == 0 {
				parseErr("第 " + strconv.Itoa(idx+1) + " 集未解析到视频源")
				return
			}
			chosen := entries[0]
			for _, e := range entries {
				if e.Format == "m3u8" {
					chosen = e
					break
				}
			}
			parseErr("")
			selectedURL(chosen.URL)
			selectedLabel(ep.Title)
			selectedFmt(strings.ToUpper(chosen.Format))
			cacheKind(chosen.Format)
			parseMsg(fmt.Sprintf("第 %d 集 · %s", idx+1, chosen.Format))
		})
		_ = signal.Safe(doCache)
	}()
}

// HlsDestFor 为 m3u8 URL 生成本地 mp4 落盘路径，确保目录存在。
func HlsDestFor(raw string) string {
	dir := DownloadDir()
	_ = os.MkdirAll(dir, 0o755)
	return filepath.Join(dir, hlsLocalName(raw))
}

// StartHLSFetch 走 HLS 并发下载 + ffmpeg 合并链路（GX: fetchHLS(...)）。
func StartHLSFetch(raw, dest string, threads int, cb func(FetchProgress)) {
	FetchHLS(raw, dest, threads, cb)
}

// DashDestFor 为 MPD URL 生成本地 mp4 落盘路径（复用 HLS 命名逻辑）。
func DashDestFor(raw string) string {
	dir := DownloadDir()
	_ = os.MkdirAll(dir, 0o755)
	return filepath.Join(dir, dashLocalName(raw))
}

// StartDASHFetch 走 DASH/MPD 并发下载 + ffmpeg 合并链路。
func StartDASHFetch(raw, dest string, threads int, cb func(FetchProgress)) {
	FetchDASH(raw, dest, threads, cb)
}

// PickStr 供 GX 代替三元表达式（GX 不支持 ?:）。
func PickStr(cond bool, a, b string) string {
	if cond {
		return a
	}
	return b
}

// PlayPercent 返回进度条百分比：有真实播放进度时用它，否则回退快取进度。
func PlayPercent(cur, dur, cache float64) int {
	if dur > 0 {
		p := int(cur / dur * 100)
		if p < 0 { p = 0 }
		if p > 100 { p = 100 }
		return p
	}
	return int(cache)
}

// FmtTime 把秒数格式化为 mm:ss（超 1 小时用 h:mm:ss），供控制条时间显示。
// VideoOverlayTitle 画面浮层主标题：优先剧集标题，其次片源标签。
func VideoOverlayTitle(epTitle, label string) string {
	if epTitle != "" {
		return epTitle
	}
	return label
}

// VideoOverlaySubtitle 画面浮层副标题：有剧集时显示「第 N / M 集」，再拼格式。
func VideoOverlaySubtitle(cur, total int, format string) string {
	sub := ""
	if total > 0 {
		n := cur + 1
		if n < 1 {
			n = 1
		}
		sub = fmt.Sprintf("第 %d / %d 集", n, total)
	}
	if format == "" {
		return sub
	}
	if sub == "" {
		return format
	}
	return sub + " · " + format
}

func FmtTime(sec float64) string {
	if sec < 0 { sec = 0 }
	s := int(sec)
	h := s / 3600
	m := (s % 3600) / 60
	ss := s % 60
	if h > 0 {
		return fmt.Sprintf("%d:%02d:%02d", h, m, ss)
	}
	return fmt.Sprintf("%02d:%02d", m, ss)
}

// DemoEpisodes 离屏截图用的示例剧集（展示上一集/下一集与剧集网格）。
func DemoEpisodes() []sniffer.Episode {
	titles := []string{"第1集", "第2集", "第3集", "第4集", "第5集", "第6集", "第7集", "第8集", "第9集", "第10集"}
	out := make([]sniffer.Episode, len(titles))
	for i, t := range titles {
		out[i] = sniffer.Episode{
			Title: t, URL: fmt.Sprintf("https://site.test/play/%d.html", i+1),
			Index: i + 1, IsDirect: false,
		}
	}
	return out
}

// DemoEntries 离屏截图用的示例候选。
func DemoEntries() []sniffer.Entry {
	return []sniffer.Entry{
		{URL: "https://cdn.example.com/videos/sample.mp4", Format: "mp4", Source: "video", Label: "sample.mp4"},
		{URL: "https://cdn.example.com/live/index.m3u8", Format: "m3u8", Source: "source", Label: "index.m3u8"},
	}
}

// DemoVideoURL 返回用于演示/离屏截图的本地样片路径（GX_DEMO_VIDEO 指定）。
// 离屏模式下让 <video> 节点真实出现在场景树，便于验证 16:9 舞台布局。
func DemoVideoURL() string { return os.Getenv("GX_DEMO_VIDEO") }

// ---- 本地多段缓冲代理（播放走它，实现边下边播）----

var activeProxy *StreamProxy

// StartStreamProxy 为直链建立本地多段缓冲代理，返回给 <video src> 的 URL。
// 只对单文件直链（mp4/webm/mov）有意义；m3u8 是分片清单，走 HLS 合并链路。
// 建立失败返回空串，由调用方回退远端直连，保证不因缓冲能力缺失而播不了。
func StartStreamProxy(raw string, threads int) string {
	CloseStreamProxy()
	if raw == "" {
		return ""
	}
	buf, err := NewRangeBuffer(raw, threads,
		WithChunkSize(1<<20), WithLookahead(8),
		// 起播加速：开头 2 块用 128KB（实测首块 1MB 需 2.4s、64KB 仅 1.6s），
		// 让播放器更早拿到首帧数据；后续块恢复 1MB 保证吞吐。
		WithHeadChunkSize(128<<10, 2),
		WithHeader(sniffer.GlobalHeaders()))
	if err != nil {
		return ""
	}
	px, err := NewStreamProxy(buf)
	if err != nil {
		buf.Close()
		return ""
	}
	activeProxy = px
	return px.URL()
}

// CloseStreamProxy 关闭当前代理（切集/换源时调用），释放缓冲与连接。
func CloseStreamProxy() {
	if activeProxy != nil {
		activeProxy.Close()
		activeProxy = nil
	}
}

// ---- 下载引擎 ----

var activeTask *download.Task

// DestFor 根据 URL 推断本地落盘路径（~/Videos/VidPeek/<文件名>），确保目录存在。
func DestFor(raw string) string {
	name := "video.mp4"
	if u, err := url.Parse(raw); err == nil {
		base := filepath.Base(u.Path)
		if base != "" && base != "." && base != "/" {
			name = base
		}
	}
	// 去掉查询串里可能残留的字符，避免落盘为奇怪文件名。
	if i := strings.IndexAny(name, "?#"); i >= 0 {
		name = name[:i]
	}
	dir := DownloadDir()
	_ = os.MkdirAll(dir, 0o755)
	return filepath.Join(dir, name)
}

// DownloadDir 返回下载目录，可用 GX_DOWNLOAD_DIR 覆盖。
func DownloadDir() string {
	if d := os.Getenv("GX_DOWNLOAD_DIR"); d != "" {
		return d
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return filepath.Join("vidpeek-downloads")
	}
	return filepath.Join(home, "Videos", "VidPeek")
}

// StartFetch 启动多线程下载。回调在 worker 线程触发，GX 侧用 Signal.safe 回投。
func StartFetch(raw, dest string, threads int, cb func(FetchProgress)) {
	if activeTask != nil {
		activeTask.Cancel()
	}
	if threads < 1 {
		threads = 8
	}
	if threads > 32 {
		threads = 32
	}
	task := download.NewTask(download.Options{
		URL:     raw,
		Dest:    dest,
		Threads: threads,
		Header:  sniffer.GlobalHeaders(),
		OnProgress: func(p download.Progress) {
			cb(FetchProgress{
				Percent:    p.Percent,
				Speed:      sniffer.HumanBytes(p.Speed),
				LoadedText: fmt.Sprintf("%s / %s", humanBytes(p.Loaded), humanBytes(p.Total)),
				State:      "running",
			})
		},
		OnState: func(s string) {
			state := s
			switch s {
			case download.StateDone:
				state = "done"
			case download.StateError:
				state = "error"
			case download.StatePaused:
				state = "paused"
			case download.StateCanceled:
				state = "canceled"
			}
			cb(FetchProgress{State: state})
		},
		OnError: func(err error) {
			cb(FetchProgress{State: "error", ErrMsg: err.Error()})
		},
	})
	activeTask = task
	task.Start()
}

func humanBytes(n int64) string {
	if n <= 0 {
		return "0 B"
	}
	units := []string{"B", "KB", "MB", "GB"}
	f := float64(n)
	i := 0
	for f >= 1024 && i < len(units)-1 {
		f /= 1024
		i++
	}
	return fmt.Sprintf("%.1f %s", f, units[i])
}

// CancelFetch / PauseFetch / ResumeFetch 命令式控制（GX: cancelFetch() 等）。
func CancelFetch() {
	if activeTask != nil {
		activeTask.Cancel()
	}
}

func PauseFetch() {
	if activeTask != nil {
		activeTask.Pause()
	}
}

func ResumeFetch() {
	if activeTask != nil {
		activeTask.Resume()
	}
}

// ---- Video ref 句柄（GX 通过 ref={bindVideo} 绑定，按钮调 videoPlay 等）----

var vidHandle *scene.VideoHandle

func BindVideo(el *scene.Element) { vidHandle = el.GetVideo() }
func VideoPlay() {
	if vidHandle != nil {
		vidHandle.Play()
	}
}
func VideoPause() {
	if vidHandle != nil {
		vidHandle.Pause()
	}
}
func VideoReplay() {
	if vidHandle != nil {
		vidHandle.Stop()
		vidHandle.Play()
	}
}

// ---- 离屏 / 启动 ----

func OffscreenMode() bool { return os.Getenv("GX_OFFSCREEN") != "" }

// ---- 强类型 widget 构造（GX JSX 无法识别外部 Go 包的 struct props，改在 Go 侧构造）----

// Ico 构造内置矢量图标（play/pause/bolt/link/waveform…），替代廉价的字符符号。
// widgets.Icon 用 scene.Get[string] 读静态字符串 props，不能传 signal（会被断言成零值）。
func Ico(name, size, color string) *scene.Instance {
	return widgets.Icon(scene.Props{
		"name":  name,
		"size":  size,
		"color": color,
	})
}

// IcoPlay / IcoPause 是静态图标实例，供 GX 在播放状态分支里择一渲染
// （图标名在构建期就要确定，不能用信号动态切换）。
func IcoPlay() *scene.Instance  { return Ico("play", "16", "#f5f5f7") }
func IcoPause() *scene.Instance { return Ico("pause", "16", "#f5f5f7") }

// IcoSVG 从原始 SVG 文本构造矢量图标（用于内置图标集没有的主流图标）。
// widgets.Icon 的 src 分支会把 currentColor 替换为 color。
func IcoSVG(svg, size, color string) *scene.Instance {
	return widgets.Icon(scene.Props{
		"src":   svg,
		"size":  size,
		"color": color,
	})
}

// IcoFullscreen / IcoExitFullscreen 是主流「四角对角箭头」全屏图标的静态实例，
// 供全屏按钮按状态择一渲染（进入=箭头向外，退出=箭头向内）。
func IcoFullscreen() *scene.Instance     { return IcoSVG(svgFullscreenEnter, "15", "#f5f5f7") }
func IcoExitFullscreen() *scene.Instance { return IcoSVG(svgFullscreenExit, "15", "#f5f5f7") }

// VideoRate 通过 ref 设置倍速。
func VideoRate(r float64) {
	if vidHandle != nil {
		vidHandle.SetPlaybackRate(r)
	}
}

// Btn 构造预制按钮。variant: primary/secondary/ghost/danger。
func Btn(label, variant string, onClick func()) *scene.Instance {
	return widgets.Button(widgets.ButtonProps{
		Label:   signal.New(label),
		Variant: signal.New(variant),
		Width:   signal.New(""),
		Height:  signal.New(""),
		Icon:    signal.New(""),
		OnClick: scene.Handler(func(ctx scene.EventContext) { onClick() }),
	})
}

// UrlInput 构造绑定到 pageURL signal 的预制输入框（保留 IME/焦点接线）。
func UrlInput() *scene.Instance {
	return widgets.Input(widgets.InputProps{
		Id:          signal.New("url-input"),
		Value:       pageURL,
		Placeholder: signal.New("https://example.com/post/123"),
		Width:       signal.New("100%"),
		Tone:        signal.New("primary"),
		Icon:        signal.New(""),
		OnInput:     widgets.BindInput(func(s string) { pageURL(s) }),
	})
}

// ProgressBar 构造绑定到下载百分比的预制进度条。pct 传 getter 保持响应式。
func ProgressBar(pct func() int, label func() string) *scene.Instance {
	return widgets.Progress(widgets.ProgressProps{
		Value: signal.Computed(pct),
		Width: signal.New("100%"),
		Tone:  signal.New("primary"),
		Label: signal.Computed(label),
	})
}

// bootMark 冷启动阶段计时：仅当 GX_BOOT_PROFILE 设置时打印（默认零开销）。
func bootMark(label string, since time.Time) {
	if os.Getenv("GX_BOOT_PROFILE") != "" {
		fmt.Fprintf(os.Stderr, "[boot-go] %s: %.2fms\n", label, float64(time.Since(since).Microseconds())/1000)
	}
}

// Launch 是 GX main 调用的唯一入口：解析 -offscreen 分支，否则装配 Rust 后端并跑主循环。
func Launch(build func() any) {
	bootT0 := time.Now()
	offscreen := flag.Bool("offscreen", false, "离屏渲染真实场景树并输出截图")
	outDir := flag.String("out", ".", "离屏输出目录")
	flag.Parse()

	if *offscreen {
		if err := runOffscreen(build, *outDir); err != nil {
			fmt.Fprintln(os.Stderr, "offscreen 失败:", err)
			os.Exit(1)
		}
		return
	}

	bootMark("go_to_launch", bootT0)
	handle := app.Use(rb.NewBackend())
	bootMark("app_use_backend", bootT0)
	appWin, err := handle.Render(build, app.WindowConfig{
		Title: "VidPeek · 网页视频本地影院", Width: 1180, Height: 780,
	})
	if err != nil {
		panic(err)
	}
	bootMark("window_render(first_frame)", bootT0)
	defer handle.Close()

	win := handle.WindowOf(appWin).(*rb.Window)
	win.BindApp(appWin)
	win.SetDispatcher(func(ev rb.InputEvent) {
		switch ev.Kind {
		case "ime_commit":
			widgets.ClearPreedit()
			for _, ch := range ev.Text {
				widgets.InputChar(focusedInput(appWin), ch)
			}
		case "ime_preedit":
			widgets.InputPreedit(focusedInput(appWin), ev.Text)
		case "focus":
			widgets.Focus(findNode(appWin, ev.NodeID))
		case "backspace":
			widgets.InputBackspace(focusedInput(appWin))
		case "key":
			// F11 切换全屏（ESC 被后端硬编码为退出应用，不能用于退出全屏）。
			// 只响应按下沿，避免长按 repeat 反复切换。
			if ev.Text == "F11" && ev.Event != "repeat" {
				on := ToggleFullscreen()
				_ = signal.Safe(func() { fullscreen(on) })
			}
		case "click":
			if n := findNode(appWin, ev.NodeID); n != nil {
				widgets.Focus(n)
				n.DispatchBubble("onClick", scene.EventContext{
					Raw: "rust-pointer",
					Synthetic: &scene.SyntheticEvent{
						Type: scene.EvClick, NativeName: "onClick",
						Target: n, CurrentTarget: n,
						X: float64(ev.X), Y: float64(ev.Y),
					},
				})
			}
		}
	})
	// 播放进度轮询：后端解码器每帧推进 currentTime，这里定时读权威状态回投到
	// GX signal，驱动进度条与时间显示。VideoHandle.State 的 caps 句柄在 GX ref
	// 绑定路径下拿不到注入能力，故直接走 window.VideoState(nodeID)。
	startVideoProgressLoop(appWin, win)

	// 窗口尺寸轮询：全屏/缩放后读真实逻辑尺寸，算出 16:9 的 video 像素尺寸回投，
	// 让画面在任何窗口态都保持主流比例并居中铺满（video 组件的 width/height
	// 必须是显式像素——Rust 解码层把 100% 解析成 0×0 会黑屏）。
	startWindowSizeLoop(win)

	// 演示等待动画：GX_DEMO_WAIT 指定时进入持续「解析中」状态（真实窗口录屏验证动效用）。
	if os.Getenv("GX_DEMO_WAIT") != "" {
		go func() {
			time.Sleep(300 * time.Millisecond)
			_ = signal.Safe(func() {
				pageURL("https://example.com/anime/play/1.html")
				parsing(true)
				parseMsg("正在解析片源…")
				parseBy("苹果CMS加密")
			})
		}()
	}

	// 演示自动播放：GX_DEMO_VIDEO 指定本地样片时自动起播（真实窗口录屏用）。
	if demoVideo := os.Getenv("GX_DEMO_VIDEO"); demoVideo != "" {
		go func() {
			time.Sleep(1200 * time.Millisecond)
			_ = signal.Safe(func() {
				videoSrc(demoVideo)
				playing(true)
			})
			time.Sleep(600 * time.Millisecond)
			if vidHandle != nil {
				vidHandle.Play()
			}
		}()
	}
	handle.Run()
}

// startVideoProgressLoop 常驻轮询 video 节点的实时播放状态，回投 playTime/playDuration。
// video 节点是运行时按 videoSrc 条件创建的，故每次循环都重新查找其 NodeID。
func startVideoProgressLoop(a *app.App, win *rb.Window) {
	go func() {
		ticker := time.NewTicker(200 * time.Millisecond)
		defer ticker.Stop()
		for range ticker.C {
			if a == nil || a.Instance() == nil || win == nil {
				continue
			}
			id := findVideoNodeID(a.Instance().Root())
			if id == scene.NoNode {
				_ = signal.Safe(func() {
					playTime(0)
					playDuration(0)
				})
				continue
			}
			st, ok := win.VideoState(id)
			if !ok {
				continue
			}
			_ = signal.Safe(func() {
				playTime(st.CurrentTime)
				playDuration(st.Duration)
			})
		}
	}()
}

// startWindowSizeLoop 常驻轮询真实窗口逻辑尺寸，算出 16:9 的 video 像素尺寸
// 回投 GX。仅在尺寸变化时投递，避免无谓重建场景树。全屏/拖拽缩放时自动适配。
func startWindowSizeLoop(win *rb.Window) {
	go func() {
		ticker := time.NewTicker(300 * time.Millisecond)
		defer ticker.Stop()
		lastW, lastH := win.DebugWindowSize()
		vw, vh := StageVideoSize(lastW, lastH)
		_ = signal.Safe(func() {
			winW(lastW)
			winH(lastH)
			videoW(vw)
			videoH(vh)
		})
		for range ticker.C {
			if win == nil {
				continue
			}
			w, h := win.DebugWindowSize()
			if w == lastW && h == lastH {
				continue
			}
			lastW, lastH = w, h
			vw, vh := StageVideoSize(w, h)
			nw, nh, nvw, nvh := w, h, vw, vh
			_ = signal.Safe(func() {
				winW(nw)
				winH(nh)
				videoW(nvw)
				videoH(nvh)
			})
		}
	}()
}

// findVideoNodeID 在场景树中查找 kind=video 的节点 ID。
func findVideoNodeID(n *scene.Node) scene.NodeID {
	if n == nil {
		return scene.NoNode
	}
	if strings.EqualFold(n.Kind, "video") && n.ID != scene.NoNode {
		return n.ID
	}
	for _, c := range n.Children {
		if id := findVideoNodeID(c); id != scene.NoNode {
			return id
		}
	}
	return scene.NoNode
}

func findNode(a *app.App, id string) *scene.Node {
	if a == nil || a.Instance() == nil {
		return nil
	}
	return findNodeIn(a.Instance().Root(), id)
}

func findNodeIn(n *scene.Node, id string) *scene.Node {
	if n == nil {
		return nil
	}
	if n.ID.String() == id {
		return n
	}
	for _, c := range n.Children {
		if hit := findNodeIn(c, id); hit != nil {
			return hit
		}
	}
	return nil
}

func focusedInput(a *app.App) *scene.Node {
	if a == nil || a.Instance() == nil {
		return nil
	}
	return widgets.FocusedInputIn(a.Instance().Root())
}

// runOffscreen 复用 GX 生成的同一份 build，走 GPU 离屏探针产出 PNG + 节点树。
func runOffscreen(build func() any, outDir string) error {
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return err
	}
	bp := &probe.AppBlueprint{
		Name: "vidpeek", Title: "VidPeek · 网页视频本地影院",
		Width: 1180, Height: 780, Kind: "gx", Build: build,
	}
	cfg := probe.OffscreenConfig{
		Mode: probe.RenderModeGPUOffscreen, Width: 1180, Height: 780,
		App: "vidpeek",
		Determinism: probe.DeterminismConfig{FixedClockUnixNano: 1700000000000000000, DPR: 1},
	}
	driver := probe.AppDriver(rb.NewGPUProbeDriver())
	defer driver.Close()
	if err := driver.LoadApp(bp, cfg); err != nil {
		return err
	}
	pngPath := filepath.Join(outDir, "preview.png")
	snap, err := driver.Snapshot(probe.SnapshotOpts{Screenshot: true, PNGPath: pngPath, WithTree: true})
	if err != nil {
		return err
	}
	data, _ := json.MarshalIndent(snap, "", "  ")
	_ = os.WriteFile(filepath.Join(outDir, "preview-tree.json"), append(data, '\n'), 0o644)
	fmt.Printf("offscreen ok: backend=%s nodes=%d png=%s\n", snap.Backend, len(probe.FlattenTree(snap.Tree)), snap.PNGPath)
	return nil
}
