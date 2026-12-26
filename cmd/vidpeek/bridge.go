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
	"bufio"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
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
	Percent    float64
	Speed      string
	LoadedText string
	State      string // running / paused / done / error / canceled
	ErrMsg     string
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
// onStage 非空时回调整个解析链的阶段切换（供 UI 显示分段进度），可为 nil。
func ParsePageTraced(pageURL string, onStage func(string)) (sniffer.ParseResult, error) {
	return sniffer.FetchWithTrace(pageURL, sniffer.Options{Timeout: 12 * time.Second, Browser: true, OnStage: onStage})
}

// classifyParseError 把 sniffer 的原始错误归类成（标题, 建议）供 UI 错误卡片展示。
// 关键词口径与 sniffer 错误文案对齐（"返回 HTTP %d" / "抓取 %q 失败: %w" 等）；
// 建议必须可操作——告诉用户下一步具体做什么，而不是笼统的「请重试」。
func classifyParseError(err error) (string, string) {
	if err == nil {
		return "", ""
	}
	msg := err.Error()
	switch {
	case strings.Contains(msg, "超时"), strings.Contains(msg, "Timeout"),
		strings.Contains(msg, "timeout"), strings.Contains(msg, "deadline exceeded"):
		return "网络超时", "站点响应太慢或网络不畅，稍后重试；也可以直接粘贴 .mp4/.m3u8 直链，跳过页面解析"
	case strings.Contains(msg, "no such host"), strings.Contains(msg, "connection refused"),
		strings.Contains(msg, "network is unreachable"), strings.Contains(msg, "dial "),
		strings.Contains(msg, "EOF"), strings.Contains(msg, "reset by peer"):
		return "无法连接站点", "检查网址拼写与网络连接；站点可能已下线、限制地区访问或需要代理。也可直接粘贴 .mp4/.m3u8 直链试试"
	case strings.Contains(msg, "HTTP 403"), strings.Contains(msg, "HTTP 412"),
		strings.Contains(msg, "HTTP 429"), strings.Contains(msg, "HTTP 5"):
		return "站点拒绝访问", "站点有反爬校验。点「同步 Cookie」后重试；仍不行可在系统浏览器打开页面，复制视频直链粘贴过来"
	case strings.Contains(msg, "certificate"), strings.Contains(msg, "x509"), strings.Contains(msg, "TLS"):
		return "证书异常", "站点 HTTPS 证书有问题（浏览器通常会放行，本地解析不会）。换 http:// 链接或直接粘贴视频直链"
	case strings.Contains(msg, "非法 URL"), strings.Contains(msg, "URL 为空"):
		return "地址无效", "粘贴完整的网页地址（以 http:// 或 https:// 开头），或直接粘贴 .mp4/.m3u8/.mpd 视频直链"
	default:
		return "解析失败", "这个页面可能需要登录或播放器是纯 JS 渲染。可重新解析一次，或直接粘贴 .mp4/.m3u8 视频直链"
	}
}

// noResultHint 是「页面能打开但没解析出视频」的操作建议（parseErr 为空、parseHint 非空）。
const noResultHint = "这个页面可能是纯 JS 播放器或需要登录。试试：① 点「同步 Cookie」后重新解析 ② 直接粘贴 .mp4/.m3u8 视频直链 ③ 在系统浏览器里播放，复制视频地址"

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
			cookieHint(classifyCookieIssue(err, res))
		})
	}()
}

// EmptyWarnings 供 GX 声明 sig 的空切片初值（预留给 Cookie 警告展示）。
func EmptyWarnings() []string { return []string{} }

// classifyCookieIssue 把 Cookie 同步结果归为可操作引导文案；一切正常返回空。
// 覆盖四类高频问题：站点未登录 / Chrome 正在运行导致数据库锁 / App-Bound v20 加密 /
// 本机无 Chrome 数据目录。建议里始终给出不依赖 Cookie 的退路（直链/浏览器兜底）。
func classifyCookieIssue(err error, res sniffer.ChromeCookieResult) string {
	if err != nil {
		msg := err.Error()
		switch {
		case strings.Contains(msg, "正在使用") || strings.Contains(msg, "locked") || strings.Contains(msg, "database is locked"):
			return "Chrome 正在运行，Cookie 数据库被锁定。完全退出 Chrome（含后台进程）后重试，或直接粘贴视频直链"
		case strings.Contains(msg, "提取域名"):
			return "粘贴的地址无法识别站点域名。检查网址拼写，或直接粘贴 .mp4/.m3u8 视频直链"
		default:
			return "Cookie 同步失败不影响基本解析。重试一次，或直接粘贴视频直链"
		}
	}
	if res.Count > 0 {
		return ""
	}
	for _, w := range res.Warnings {
		switch {
		case strings.Contains(w, "App-Bound") || strings.Contains(w, "app-bound"):
			return "新版本 Chrome 的加密无法本地解密。在系统浏览器登录站点后用普通解析即可（浏览器兜底自带登录态），或直接粘贴视频直链"
		case strings.Contains(w, "没有该站点的可用 Cookie"):
			return "该站点需要登录才有视频源。先在浏览器登录后再解析，或直接粘贴视频直链"
		case strings.Contains(w, "未在本机找到"):
			return "本机没有检测到 Chrome/Edge。不装也能用：直接粘贴视频直链，或解析后用浏览器兜底"
		}
	}
	if len(res.Warnings) > 0 {
		return "Cookie 未同步：" + res.Warnings[0] + "。仍可直接粘贴视频直链解析"
	}
	// 0 个 Cookie 且无明确警告：站点大概率无需登录或 Cookie 已过期，给通用退路。
	return "本机没有同步到该站点的 Cookie（未登录或已过期）。仍可直接解析，或粘贴视频直链"
}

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
// parseSeq 每次解析自增；回投时比对，防止超时/新解析的迟到结果覆盖当前状态。
var parseSeq atomic.Int64

// parseWatchdogMs 解析整体硬超时。解析链是串行策略（HTTP 各 12s + 浏览器兜底 40s），
// 且 Windows 上 Chrome Cookie 的 DPAPI/SQLite 没有超时保护——任何一步卡住，
// 旧实现里 parsing(false) 永远不会被调用，界面就一直转圈。watchdog 到点强制收尾。
// parseWatchdogMs 解析整体硬超时（毫秒）。var 而非 const：测试里调小以验证
// watchdog 生命周期（成功后不得覆盖、CAS 不误伤新一轮解析）。
var parseWatchdogMs = 55000

func ParseAsync(raw string) {
	seq := parseSeq.Add(1)
	parsing(true)
	parseMsg("正在同步 Cookie…")
	parseErr("")
	parseHint("")
	parseBy("")
	parseStage("")
	parseElapsed(0)
	// alive 判断本次解析是否仍是最新的一次；旧结果/超时后的迟到回投一律丢弃。
	alive := func() bool { return parseSeq.Load() == seq }
	// watchdog：整条解析链路的硬超时，覆盖串行策略最坏耗时（HTTP 12s + 浏览器 40s）。
	// 到点若本次解析仍在进行，强制退出转圈并给出明确提示，绝不让界面无限转。
	//
	// 生命周期缺陷修复（评审 P1）：旧实现用裸 AfterFunc 且成功后从不作废本次 seq，
	// 解析成功 55s 后 watchdog 仍触发、alive()==true，把已成功的结果覆盖成「超时」；
	// 且 alive() 检查与 Add(1) 之间存在竞态，旧 watchdog 可能误伤新一轮解析。
	// 修复：① CAS 作废——watchdog 只在「本次 seq 仍是当前值」时生效，正常完成
	// 路径会先 CAS 作废自身；② 完成时 Stop——正常路径主动停表，双保险。
	wd := time.AfterFunc(time.Duration(parseWatchdogMs)*time.Millisecond, func() {
		if !parseSeq.CompareAndSwap(seq, seq+1) {
			return // 本次解析已正常完成（CAS 作废过）或新一轮解析已启动
		}
		_ = signal.Safe(func() {
			parsing(false)
			parseErr(fmt.Sprintf("解析超时（超过 %d 秒）", parseWatchdogMs/1000))
			parseMsg("网络超时")
			parseHint("站点响应太慢或网络不畅。稍后重试；也可以直接粘贴 .mp4/.m3u8 直链，跳过页面解析")
			parseBy("")
		})
	})
	go func() {
		defer func() {
			wd.Stop()                  // 正常完成：停表（watchdog 若已触发则 CAS 已保证无害）
			parseSeq.CompareAndSwap(seq, seq+1) // 解析收尾：作废本次 seq，迟到结果与 watchdog 都不再生效
		}()
		// 直链（.mp4/.m3u8 等）无需登录态：跳过 Cookie 同步，也不做 Cookie 引导——
		// 否则「站点需要登录」的提示对直链场景是纯噪音。
		if _, ok := sniffer.ExtractDirect(raw); ok {
			_ = signal.Safe(func() { cookieMsg("直链播放无需同步 Cookie"); cookieCount(0); cookieHint("") })
		} else {
			// 先同步本机 Chrome Cookie（本地 SQLite 读取，通常几十毫秒），
			// 确保后续 sniffer/下载请求都带上登录态；再开始解析。
			cookieResult, cookieErr := sniffer.SyncChromeCookies(raw)
			if !alive() {
				return
			}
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
				cookieHint(classifyCookieIssue(cookieErr, cookieResult))
			})
		}

		// 阶段进度：让「正在解析」不再是干等一个静态文案。
		// parseElapsed 每秒回投已耗时秒数，随 parseStage 一起显示在 LoadingOrb 副标题。
		start := time.Now()
		ticker := time.NewTicker(time.Second)
		tickerStop := make(chan struct{})
		defer func() { close(tickerStop); ticker.Stop() }()
		go func() {
			for {
				select {
				case <-tickerStop:
					return
				case <-ticker.C:
					if !alive() {
						return
					}
					sec := int(time.Since(start).Seconds())
					_ = signal.Safe(func() { parseElapsed(sec) })
				}
			}
		}()
		_ = signal.Safe(func() { parseMsg("正在解析…"); parseElapsed(0) })
		result, err := ParsePageTraced(raw, func(stage string) {
			_ = signal.Safe(func() { parseStage(stage) })
		})
		if !alive() {
			return
		}
		_ = signal.Safe(func() { parseStage(""); parseElapsed(0) })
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
		if !alive() {
			return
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
				title, hint := classifyParseError(err)
				parseMsg(title)
				parseHint(hint)
				parseBy("")
				return
			}
			if len(entries) == 0 {
				candidates(entries)
				parseMsg("未发现可下载的视频")
				parseHint(noResultHint)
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
			parseHint("")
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

// ---- 剧集网格局部滚动 ----
// 剧集区用固定视口高度 + overflow:auto 独立滚动，不采用分页，也不让右栏整体滚动。
// 右栏总高 winH-90，减去上部固定段（片源输入/解析/可用视频/剧集标题/快取线程，
// 约 430px）即为剧集网格可视高度；小窗口时保底 160px，保证滚动条始终可用。
func EpGridHeight(winH int) int {
	h := winH - 90 - 430
	if h < 160 {
		h = 160
	}
	return h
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

// StartEpisodePlayback 为切集/选源后的直链立即起播。
//
// 关键：不走 doCache 的全量下载——那样要等整集落盘才 videoSrc，点击后长时间
// 停在「正在准备播放…」，看起来「不能播放且卡住」。改为建立本地多段缓冲代理
// 边下边播：probe/首块预取在后台线程完成（上限 8s），不阻塞 UI；拿到代理地址后
// 回投 videoSrc + playing + VideoPlay，用户点集后尽快出画面。
// 清单源（m3u8/mpd）不是单文件 Range 源，直接交给 video 的 HLS/DASH 解码。
func StartEpisodePlayback(raw, format string, th int) {
	if raw == "" {
		return
	}
	token := beginPlayback()
	go func() {
		src := raw
		f := strings.ToLower(format)
		if f != "m3u8" && f != "mpd" {
			proxied, err := startProxyFor(token, raw, th)
			if err != nil {
				// 被更新的播放请求取代不算失败：不要回投错误覆盖新请求的状态。
				if errors.Is(err, errPlaySuperseded) {
					return
				}
				// 建代理失败：不要回投原始 URL 让 ffmpeg 裸连（易被防盗链挡→黑屏无反馈），
				// 而是明确告知用户，并把播放态复位。
				_ = signal.Safe(func() {
					playing(false)
					videoErr("缓冲代理建立失败：" + errText(err) + "。请检查网络或换一个片源")
				})
				return
			}
			src = proxied
		}
		if !playSessionValid(token) {
			return // 旧请求迟到：不覆盖新请求的 videoSrc
		}
		markPlayStart()
		_ = signal.Safe(func() {
			videoErr("")
			videoSrc(src)
			playing(true)
			VideoPlay()
		})
	}()
}

// errText 把可能为 nil 的 error 转成可读文案。
func errText(err error) string {
	if err == nil {
		return "源不可达"
	}
	return err.Error()
}

// StartPlayAsync 供 GX 的 doPlay 调用：在后台线程建本地缓冲代理并预热，
// 拿到地址后回投 videoSrc + playing + VideoPlay。
//
// 关键：绝不在 UI 线程同步做这件事。GX 的 onClick 在 UI 线程同步派发，
// StartStreamProxy 内部 WaitWarm(10,12s) 慢源上最长阻塞 12 秒——表现为
// 「点了播放没画面/界面卡死」。后台化后界面立即进入播放态，缓冲就绪即出画面。
func StartPlayAsync(raw, format string, th int) {
	if raw == "" {
		return
	}
	token := beginPlayback()
	go func() {
		src := raw
		f := strings.ToLower(format)
		if f != "m3u8" && f != "mpd" {
			proxied, err := startProxyFor(token, raw, th)
			if err != nil {
				if errors.Is(err, errPlaySuperseded) {
					return // 被更新的播放请求取代，不回投错误
				}
				_ = signal.Safe(func() {
					playing(false)
					videoErr("缓冲代理建立失败：" + errText(err) + "。请检查网络或换一个片源")
				})
				return
			}
			src = proxied
		}
		if !playSessionValid(token) {
			return // 旧请求迟到：不覆盖新请求的 videoSrc
		}
		markPlayStart()
		_ = signal.Safe(func() {
			videoErr("")
			videoSrc(src)
			playing(true)
			VideoPlay()
		})
	}()
}

// SelectEpisodeAsync 选中一集。直链直接用；剧集页则抓该页提取视频源（优先 m3u8）
// 再回投。epTitle 展示在舞台，idx 用于上一集/下一集定位。
func SelectEpisodeAsync(ep sniffer.Episode, idx int) {
	if RecordDemoMode() {
		RecordDemoSelectEpisode(idx)
		return
	}
	beginPlayback()  // 切集：作废在途播放请求并释放上一集的多段缓冲
	CancelFetch()    // 切集：取消上一集的全量下载，避免旧任务占带宽/CPU 拖住新集起播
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
		raw, format := ep.URL, ep.Format
		_ = signal.Safe(func() {
			selectedURL(raw)
			selectedLabel(ep.Title)
			selectedFmt(strings.ToUpper(format))
			cacheKind(format)
			parseMsg(fmt.Sprintf("第 %d 集 · 直链", idx+1))
			dlState("done")
			dlBytes("边下边播")
		})
		StartEpisodePlayback(raw, format, threads())
		return
	}
	go func() {
		entries, err := ParsePage(ep.URL)
		if err != nil || len(entries) == 0 {
			_ = signal.Safe(func() {
				parseErr("第 " + strconv.Itoa(idx+1) + " 集未解析到视频源")
			})
			return
		}
		chosen := entries[0]
		for _, e := range entries {
			if e.Format == "m3u8" {
				chosen = e
				break
			}
		}
		raw, format := chosen.URL, chosen.Format
		_ = signal.Safe(func() {
			parseErr("")
			selectedURL(raw)
			selectedLabel(ep.Title)
			selectedFmt(strings.ToUpper(format))
			cacheKind(format)
			parseMsg(fmt.Sprintf("第 %d 集 · %s", idx+1, format))
			dlState("done")
			dlBytes("边下边播")
		})
		StartEpisodePlayback(raw, format, threads())
	}()
}

// HlsDestFor 为 m3u8 URL 生成本地 mp4 落盘路径，确保目录存在。
func HlsDestFor(raw string) string {
	dir := DownloadDir()
	_ = os.MkdirAll(dir, 0o755)
	return filepath.Join(dir, hlsLocalName(raw))
}

// StartHLSFetch 走 HLS 并发下载 + ffmpeg 合并链路（GX: fetchHLS(...)）。
// 通过 beginMediaTask 注册到统一取消生命周期（CancelFetch 可中断）。
func StartHLSFetch(raw, dest string, threads int, cb func(FetchProgress)) {
	ctx, _ := beginMediaTask()
	FetchHLSCtx(ctx, raw, dest, threads, cb)
}

// DashDestFor 为 MPD URL 生成本地 mp4 落盘路径（复用 HLS 命名逻辑）。
func DashDestFor(raw string) string {
	dir := DownloadDir()
	_ = os.MkdirAll(dir, 0o755)
	return filepath.Join(dir, dashLocalName(raw))
}

// StartDASHFetch 走 DASH/MPD 并发下载 + ffmpeg 合并链路。
// 通过 beginMediaTask 注册到统一取消生命周期（CancelFetch 可中断）。
func StartDASHFetch(raw, dest string, threads int, cb func(FetchProgress)) {
	ctx, _ := beginMediaTask()
	FetchDASHCtx(ctx, raw, dest, threads, cb)
}

// PickStr 供 GX 代替三元表达式（GX 不支持 ?:）。
func PickStr(cond bool, a, b string) string {
	if cond {
		return a
	}
	return b
}

// ParseStageSub 解析中的 LoadingOrb 副标题：显示当前阶段与已耗时秒数（如「抓取页面 · 12s」）。
// 阶段未回投时退回通用文案 msg。start 已耗时由 parseElapsed 信号驱动，解析结束归零不显示。
func ParseStageSub(stage, elapsedSec string) string {
	if stage == "" {
		return "正在解析片源"
	}
	return stage + " · " + elapsedSec + "s"
}

// PlayPercent 返回进度条百分比：有真实播放进度时用它，否则回退快取进度。
func PlayPercent(cur, dur, cache float64) int {
	if dur > 0 {
		p := int(cur / dur * 100)
		if p < 0 {
			p = 0
		}
		if p > 100 {
			p = 100
		}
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
	if sec < 0 {
		sec = 0
	}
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
// GX_DEMO_EPISODES 指定大于 0 时生成 N 集，用于真实窗口滚动验证（默认仍为 10 集）。
func DemoEpisodes() []sniffer.Episode {
	n := 10
	if v := os.Getenv("GX_DEMO_EPISODES"); v != "" {
		if k, err := strconv.Atoi(v); err == nil && k > 0 {
			n = k
		}
	}
	out := make([]sniffer.Episode, n)
	for i := 0; i < n; i++ {
		out[i] = sniffer.Episode{
			Title: fmt.Sprintf("第%d集", i+1), URL: fmt.Sprintf("https://site.test/play/%d.html", i+1),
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

// ---- 录制演示模式（GX_RECORD_DEMO）----
//
// 仅用于录屏演示「播放网站视频 → 切第1集 → 切集数」的完整交互，正常用户不启用。
// 背景：omofuna 的真实片源是 HEVC 1920×1080，在无 GPU 的 Xvfb 录制环境里
// ffmpeg 实时转 RGBA 过慢导致黑屏；演示用样片是从该站点真实视频转码的 h264
// 小分辨率副本（内容仍是那个网站的真实画面），保证录制时光滑出帧。
// 样片路径由 GX_RECORD_EP1 / GX_RECORD_EP50 指定；未设置时本模式不生效。
const recordDemoTitle = "牧神记"

func RecordDemoMode() bool {
	return os.Getenv("GX_RECORD_DEMO") != ""
}

func recordSample(ep int) string {
	if ep == 1 {
		return os.Getenv("GX_RECORD_EP1")
	}
	return os.Getenv("GX_RECORD_EP50")
}

// RecordDemoInit 在真实窗口下注入一整套「已解析出片源」的演示状态，并起播指定集。
func RecordDemoInit() {
	ep1, ep50 := recordSample(1), recordSample(50)
	if ep1 == "" && ep50 == "" {
		return
	}
	eps := make([]sniffer.Episode, 131)
	for i := range eps {
		eps[i] = sniffer.Episode{
			Title: fmt.Sprintf("第%d集", i+1),
			URL:   fmt.Sprintf("https://www.omofuna.com/anime/4d99d345ec44951e827d6ea1/play/1/%d.html", i+1),
			Index: i + 1,
		}
	}
	src := ep50
	if src == "" {
		src = ep1
	}
	_ = signal.Safe(func() {
		pageURL("https://www.omofuna.com/anime/4d99d345ec44951e827d6ea1/play/1/50.html")
		mediaTitle(recordDemoTitle)
		candidates([]sniffer.Entry{{URL: src, Format: "mp4", Source: "video", Label: "牧神记 · 第50集"}})
		selectedURL(src)
		selectedLabel("第50集")
		selectedFmt("MP4")
		parseMsg("1 个片源 · 苹果CMS加密")
		parseBy("苹果CMS加密")
		episodes(eps)
		currentEp(49)
		epTitle("第50集")
		dlState("done")
		dlPercent(100)
		dlSpeed("8.4 MB/s")
		dlBytes("本地就绪")
		videoSrc(src)
		playing(true)
	})
	go func() {
		time.Sleep(900 * time.Millisecond)
		VideoPlay()
		// GX_RECORD_AUTO=1：按时间轴自动切集，供无人值守录屏使用（GUI 点击在无 WM 的 Xvfb 下不可靠）。
		// 时间轴：0s 第50集 → 45s 第1集 → 95s 第2集 → 145s 第3集，切集间隔留足便于录制中看清。
		if os.Getenv("GX_RECORD_AUTO") == "1" {
			time.Sleep(45 * time.Second)
			RecordDemoSelectEpisode(0) // 切第1集
			time.Sleep(50 * time.Second)
			RecordDemoSelectEpisode(1) // 切第2集
			time.Sleep(50 * time.Second)
			RecordDemoSelectEpisode(2) // 切第3集
		}
	}()
}

// RecordDemoSelectEpisode 演示模式下切集：只换本地样片 + 标题，不走网络解析。
func RecordDemoSelectEpisode(idx int) {
	src := recordSample(idx + 1)
	if src == "" {
		src = recordSample(50)
	}
	if src == "" {
		return
	}
	label := fmt.Sprintf("第%d集", idx+1)
	_ = signal.Safe(func() {
		currentEp(idx)
		epTitle(label)
		selectedLabel(label)
		videoSrc("")
		playing(false)
	})
	time.Sleep(350 * time.Millisecond)
	_ = signal.Safe(func() {
		videoSrc(src)
		playing(true)
	})
	go func() {
		time.Sleep(700 * time.Millisecond)
		VideoPlay()
	}()
}

// ---- AI 超分（Real-ESRGAN x2，GPU 自适应，3D 动漫纹理重建）----
//
// 设计：GX 的 <video> 无法插入实时滤镜，所以走离线管线——对已缓存的本地视频
// 逐帧超分，生成 2× 超清文件后切换播放。ai_upscale.py 运行时检测 CUDA：有 GPU
// 用半精度全速；无 GPU 降级 CPU（慢但可用），不会让用户在无卡机器上崩掉。
//
// 进度协议： python stdout 每行 "PROBE {json}" / "INFO ..." / "PROGRESS n" /
// "DONE path" / "ERROR ..."，本文件启动子进程后逐行扫描，回投 GX signal。

var (
	aiCmd     *exec.Cmd
	aiMu      sync.Mutex
	aiProcDir string // 当前超分进程工作目录（用于定位脚本）
)

// aiProbe 是 ai_upscale.py --probe 返回的环境快照。
type aiProbe struct {
	Python    string  `json:"python"`
	Torch     string  `json:"torch"`
	CUDA      bool    `json:"cuda"`
	Device    string  `json:"device"`
	VRAMGB    float64 `json:"vram_gb"`
	DepsOk    bool    `json:"deps_ok"`    // torch/pillow/numpy 是否齐全
	DepsError string  `json:"deps_error"` // 缺依赖原因（如 No module named 'torch'）
	Model     bool    `json:"model"`
	ModelPath string  `json:"model_path"`
	FFmpeg    bool    `json:"ffmpeg"`
	FFprobe   bool    `json:"ffprobe"`
	Error     string  `json:"error"`
}

// findPython 找一个能用的 python 解释器。
// 优先 GX_AI_PYTHON（用户机器用 Conda/venv 时可指向带 torch 的解释器），
// 再退化到 PATH 里的 python3 / python / py。
func findPython() string {
	if p := os.Getenv("GX_AI_PYTHON"); p != "" {
		if _, err := os.Stat(p); err == nil {
			return p
		}
		if resolved, err := exec.LookPath(p); err == nil {
			return resolved
		}
	}
	for _, name := range []string{"python3", "python", "py"} {
		if p, err := exec.LookPath(name); err == nil {
			return p
		}
	}
	return ""
}

// aiScript 定位 ai_upscale.py：优先可执行文件同目录，回退当前工作目录。
func aiScript() string {
	dir := "."
	if exe, err := os.Executable(); err == nil {
		dir = filepath.Dir(exe)
	}
	cand := filepath.Join(dir, "ai_upscale.py")
	if _, err := os.Stat(cand); err == nil {
		return cand
	}
	if _, err := os.Stat("ai_upscale.py"); err == nil {
		abs, _ := filepath.Abs("ai_upscale.py")
		return abs
	}
	return ""
}

// AIDestFor 由本地缓存路径生成超清文件路径（同名加 .ai2x 后缀）。
func AIDestFor(src string) string {
	ext := filepath.Ext(src)
	base := strings.TrimSuffix(src, ext)
	return base + ".ai2x" + ext
}

// AISourceFile 返回当前可用于超分的本地文件：优先 videoPath（已缓存），
// 回退 videoSrc 若是本地绝对路径。返回空串表示还没有本地片源。
func AISourceFile() string {
	for _, p := range []string{videoPath(), videoSrc()} {
		if p != "" && filepath.IsAbs(p) {
			if st, err := os.Stat(p); err == nil && st.Size() > 0 {
				return p
			}
		}
	}
	return ""
}

// StartAIUpscale 探测环境并启动超分。整个流程在后台 goroutine 里跑，
// 所有 UI 回投经 signal.Safe 投递到 UI 线程。
func StartAIUpscale() {
	aiMu.Lock()
	if aiCmd != nil {
		aiMu.Unlock()
		return // 已在运行
	}
	aiMu.Unlock()

	py := findPython()
	script := aiScript()
	if py == "" || script == "" {
		_ = signal.Safe(func() {
			aiState("error")
			aiMsg("未找到 Python 或 ai_upscale.py（需 Python3 + torch）")
		})
		return
	}

	_ = signal.Safe(func() {
		aiState("probing")
		aiProgress(0)
		aiMsg("正在探测 GPU 与模型…")
	})

	go runAIUpscale(py, script)
}

// downloadAIModel 后台下载模型，复用 stdout 协议回投进度；返回是否成功。
func downloadAIModel(py, script string) bool {
	cmd := exec.Command(py, script, "--ensure-model")
	cmd.SysProcAttr = noWindowAttr()
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		postAIError("无法启动模型下载: " + err.Error())
		return false
	}
	cmd.Stderr = cmd.Stdout
	if err := cmd.Start(); err != nil {
		postAIError("启动模型下载失败: " + err.Error())
		return false
	}
	aiMu.Lock()
	aiCmd = cmd
	aiMu.Unlock()

	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 64*1024), 64*1024)
	ok := false
	errMsg := ""
	for scanner.Scan() {
		ln := strings.TrimSpace(scanner.Text())
		if strings.HasPrefix(ln, "PROGRESS ") {
			pct, _ := strconv.Atoi(strings.TrimSpace(strings.TrimPrefix(ln, "PROGRESS ")))
			_ = signal.Safe(func() { aiProgress(pct / 4) }) // 下载占前 25% 观感
		} else if strings.HasPrefix(ln, "INFO ") {
			msg := strings.TrimPrefix(ln, "INFO ")
			_ = signal.Safe(func() { aiMsg(msg) })
		} else if strings.HasPrefix(ln, "DONE ") {
			ok = true
		} else if strings.HasPrefix(ln, "ERROR ") {
			errMsg = strings.TrimPrefix(ln, "ERROR ")
		}
	}
	_ = cmd.Wait()
	aiMu.Lock()
	aiCmd = nil
	aiMu.Unlock()
	if errMsg != "" || !ok {
		postAIError("模型下载失败: " + firstLine(errMsg))
		return false
	}
	_ = signal.Safe(func() { aiMsg("模型就绪") })
	return true
}

// InstallAIDeps 一键安装 torch/pillow/numpy。安装成功后自动重跑探测与超分，
// 让用户点一次按钮就走完「安装 → 超分 → 播放」全流程。
func InstallAIDeps() {
	aiMu.Lock()
	if aiCmd != nil {
		aiMu.Unlock()
		return
	}
	aiMu.Unlock()
	py, script := findPython(), aiScript()
	if py == "" || script == "" {
		postAIError("未找到 Python（可设 GX_AI_PYTHON 指向带 pip 的解释器）")
		return
	}

	_ = signal.Safe(func() {
		aiState("installing")
		aiProgress(15)
		aiMsg("正在安装 AI 运行时（torch 约 1-2GB）…")
	})
	go func() {
		cmd := exec.Command(py, script, "--install-deps")
		cmd.SysProcAttr = noWindowAttr()
		stdout, err := cmd.StdoutPipe()
		if err != nil {
			postAIError("无法启动安装: " + err.Error())
			return
		}
		cmd.Stderr = cmd.Stdout
		if err := cmd.Start(); err != nil {
			postAIError("启动安装失败: " + err.Error())
			return
		}
		aiMu.Lock()
		aiCmd = cmd
		aiMu.Unlock()

		scanner := bufio.NewScanner(stdout)
		scanner.Buffer(make([]byte, 64*1024), 64*1024)
		ok := false
		errMsg := ""
		for scanner.Scan() {
			ln := strings.TrimSpace(scanner.Text())
			if strings.HasPrefix(ln, "PROGRESS ") {
				pct, _ := strconv.Atoi(strings.TrimSpace(strings.TrimPrefix(ln, "PROGRESS ")))
				_ = signal.Safe(func() { aiProgress(pct) })
			} else if strings.HasPrefix(ln, "INFO ") {
				msg := strings.TrimPrefix(ln, "INFO ")
				_ = signal.Safe(func() { aiMsg(msg) })
			} else if strings.HasPrefix(ln, "DONE ") {
				ok = true
			} else if strings.HasPrefix(ln, "ERROR ") {
				errMsg = strings.TrimPrefix(ln, "ERROR ")
			}
		}
		_ = cmd.Wait()
		aiMu.Lock()
		aiCmd = nil
		aiMu.Unlock()

		if !ok || errMsg != "" {
			postAIError("安装失败: " + firstLine(errMsg))
			return
		}
		_ = signal.Safe(func() {
			aiState("idle")
			aiMsg("AI 运行时就绪，正在开始超分…")
		})
		// 无缝衔接：装完自动重跑超分（会重新探测到 CUDA 并全速推理）。
		time.Sleep(400 * time.Millisecond)
		StartAIUpscale()
	}()
}

// runAIUpscale 在后台执行：探测 -> 超分 -> 切换播放。
func runAIUpscale(py, script string) {
	// 1) 探测环境
	probeCmd := exec.Command(py, script, "--probe")
	probeCmd.SysProcAttr = noWindowAttr()
	probeOut, err := probeCmd.CombinedOutput()
	if err != nil {
		postAIError("环境探测失败: " + firstLine(string(probeOut)))
		return
	}
	var pr aiProbe
	line := jsonLine(string(probeOut), "PROBE")
	if line == "" || json.Unmarshal([]byte(line), &pr) != nil {
		postAIError("无法解析探测结果")
		return
	}
	if pr.Error != "" {
		postAIError(pr.Error)
		return
	}
	if !pr.FFmpeg || !pr.FFprobe {
		postAIError("缺少 ffmpeg（请先安装并加入 PATH）")
		return
	}
	// torch/pillow/numpy 缺失：不报错，回投 needinstall 让按钮变成「一键安装」。
	if !pr.DepsOk {
		_ = signal.Safe(func() {
			aiState("needinstall")
			aiProgress(0)
			aiMsg("缺少 AI 运行时（torch）：点按钮一键安装，约 1-2GB")
		})
		return
	}
	// 模型缺失：自动下载（分块 + 断点续传），用户机器首次使用时无感准备。
	if !pr.Model {
		_ = signal.Safe(func() {
			aiState("probing")
			aiMsg("首次使用：正在下载 AI 模型（约 64MB）…")
		})
		if !downloadAIModel(py, script) {
			return // 失败已回投
		}
	}
	devName := pr.Device
	if !pr.CUDA {
		devName = "CPU（无 CUDA，超分较慢）"
	}
	_ = signal.Safe(func() {
		aiDevice(devName)
		aiMsg("设备: " + devName)
	})

	// 2) 找本地片源
	src := AISourceFile()
	if src == "" {
		postAIError("请先等待本地缓存完成，再超分")
		return
	}
	dst := AIDestFor(src)
	// 已超分过：直接切换播放，跳过推理
	if st, err := os.Stat(dst); err == nil && st.Size() > 0 {
		aiSwitchTo(dst, "超清版已就绪（复用缓存）")
		return
	}

	// 3) 启动超分：--device auto 让脚本按 CUDA 自动选半精度或 CPU。
	cmd := exec.Command(py, script, src, dst, "--scale", "2", "--device", "auto")
	cmd.SysProcAttr = noWindowAttr()
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		postAIError("无法启动超分: " + err.Error())
		return
	}
	cmd.Stderr = cmd.Stdout // 错误也进同一管道，统一解析
	if err := cmd.Start(); err != nil {
		postAIError("启动超分失败: " + err.Error())
		return
	}
	aiMu.Lock()
	aiCmd = cmd
	aiMu.Unlock()

	_ = signal.Safe(func() {
		aiState("running")
		aiProgress(0)
		aiMsg("AI 超分中 · " + devName)
	})

	// 4) 扫描进度协议
	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 64*1024), 64*1024)
	donePath := ""
	errMsg := ""
	for scanner.Scan() {
		ln := strings.TrimSpace(scanner.Text())
		if strings.HasPrefix(ln, "PROGRESS ") {
			pct, _ := strconv.Atoi(strings.TrimSpace(strings.TrimPrefix(ln, "PROGRESS ")))
			_ = signal.Safe(func() { aiProgress(pct) })
		} else if strings.HasPrefix(ln, "INFO ") {
			msg := strings.TrimPrefix(ln, "INFO ")
			_ = signal.Safe(func() { aiMsg(msg) })
		} else if strings.HasPrefix(ln, "DONE ") {
			donePath = strings.TrimSpace(strings.TrimPrefix(ln, "DONE "))
		} else if strings.HasPrefix(ln, "ERROR ") {
			errMsg = strings.TrimPrefix(ln, "ERROR ")
		}
	}
	_ = cmd.Wait()
	aiMu.Lock()
	aiCmd = nil
	aiMu.Unlock()

	if errMsg != "" {
		postAIError(errMsg)
		return
	}
	if donePath == "" {
		// 被取消（进程被 kill）时静默回到 idle
		_ = signal.Safe(func() {
			if aiState() == "running" {
				aiState("idle")
				aiMsg("已取消超分")
			}
		})
		return
	}
	aiSwitchTo(donePath, "AI 超分完成 · 已切换到超清版")
}

// aiSwitchTo 超分完成后切换播放源到超清文件。
func aiSwitchTo(path, msg string) {
	_ = signal.Safe(func() {
		videoSrc(path)
		aiState("done")
		aiProgress(100)
		aiMsg(msg)
		playing(true)
	})
	go func() {
		time.Sleep(350 * time.Millisecond)
		VideoPlay()
	}()
}

// CancelAIUpscale 终止正在进行的超分进程。
func CancelAIUpscale() {
	aiMu.Lock()
	cmd := aiCmd
	aiMu.Unlock()
	if cmd != nil && cmd.Process != nil {
		_ = cmd.Process.Kill()
	}
	_ = signal.Safe(func() {
		aiState("idle")
		aiMsg("已取消超分")
	})
}

func postAIError(msg string) {
	_ = signal.Safe(func() {
		aiState("error")
		aiMsg(msg)
	})
}

// jsonLine 从多行输出里取第一条以 prefix 开头的整行内容。
func jsonLine(out, prefix string) string {
	for _, ln := range strings.Split(out, "\n") {
		ln = strings.TrimSpace(ln)
		if strings.HasPrefix(ln, prefix+" ") {
			return strings.TrimSpace(strings.TrimPrefix(ln, prefix+" "))
		}
	}
	return ""
}

func firstLine(s string) string {
	if i := strings.IndexAny(s, "\r\n"); i >= 0 {
		return strings.TrimSpace(s[:i])
	}
	return strings.TrimSpace(s)
}

// ---- 本地多段缓冲代理（播放走它，实现边下边播）----

var (
	proxyMu     sync.Mutex
	activeProxy *StreamProxy
	// playSeq 播放请求会话序号：每次新播放请求（点播放/切集/换源）自增。
	// StartStreamProxy 进入时记下序号、完成时校验——期间来了更新的请求则本次
	// 代理作废关闭、不注册不回投。修复旧实现里 A/B 两个并发请求互相覆盖
	// activeProxy、旧请求把新请求的 videoSrc 打回去的竞态。
	playSeq atomic.Int64

	// errPlaySuperseded 表示本次播放请求已被更新的请求取代（不是真错误，
	// 调用方不得回投 videoErr——那会覆盖新请求的状态）。
	errPlaySuperseded = errors.New("播放请求已被更新的请求取代")
)

// beginPlayback 开始一次新的播放会话：作废所有在途旧播放请求并关闭当前代理，
// 返回本次请求的会话令牌。所有播放入口（StartPlayAsync/StartEpisodePlayback）
// 在派发后台任务前调用。
func beginPlayback() int64 {
	seq := playSeq.Add(1)
	CloseStreamProxy()
	return seq
}

// playSessionValid 报告令牌 token 是否仍是最新播放请求。
func playSessionValid(token int64) bool { return playSeq.Load() == token }

// StartStreamProxy 为直链建立本地多段缓冲代理，返回给 <video src> 的 URL。
// 只对单文件直链（mp4/webm/mov）有意义；m3u8 是分片清单，走 HLS 合并链路。
// 建立失败返回空串，由调用方回退远端直连，保证不因缓冲能力缺失而播不了。
// 直接调用（无 beginPlayback 会话）时以「进入时的序号」为令牌：期间若有新播放
// 请求，本次代理在完成时自动作废。
func StartStreamProxy(raw string, threads int) (string, error) {
	return startProxyFor(playSeq.Load(), raw, threads)
}

// startProxyFor 为带会话令牌的播放请求建立缓冲代理（见 beginPlayback）。
func startProxyFor(token int64, raw string, threads int) (string, error) {
	proxyMu.Lock()
	if px := activeProxy; px != nil {
		activeProxy = nil
		proxyMu.Unlock()
		px.Close()
	} else {
		proxyMu.Unlock()
	}
	if raw == "" {
		return "", fmt.Errorf("片源地址为空")
	}
	buf, err := NewRangeBuffer(raw, threads,
		WithChunkSize(1<<20), WithLookahead(16),
		// 起播加速：开头 2 块用 128KB（实测首块 1MB 需 2.4s、64KB 仅 1.6s），
		// 让播放器更早拿到首帧数据；后续块恢复 1MB 保证吞吐。
		WithHeadChunkSize(128<<10, 2),
		WithHeader(sniffer.ScopedHeadersFor(raw, sniffer.GlobalHeaders())))
	if err != nil {
		return "", err
	}
	// 起播预缓冲：等头部若干块真正落盘再交给 ffmpeg。
	// 关键修复——旧逻辑 enqueue 完头部块就立即返回 URL，此时 buffered≈0，
	// 网络慢时 ffmpeg 一读就撞上未就绪块、阻塞在 ReadAt 的 cond.Wait，
	// 表现为"一卡一卡 + 音画不同步"。攒够水位再起播把卡顿挡在播放之前。
	// 本函数在 StartEpisodePlayback 的 goroutine 中调用，可安全等待；
	// 上限 12s，慢源仍能在超时后带已下部分起播，不会无限卡住。
	// 水位 4 块（≈2.25MB）实测起播后前 10s 仍会连续欠载冻结（8 线程下载
	// 铺开前消耗大于供给），加深到 10 块（≈8.25MB）给追赶留出余量；
	// 慢源由 12s 超时兜底，不会显著拖慢起播。
	buf.WaitWarm(10, 12*time.Second)
	px, err := NewStreamProxy(buf)
	if err != nil {
		buf.Close()
		return "", err
	}
	proxyMu.Lock()
	if !playSessionValid(token) {
		proxyMu.Unlock()
		px.Close() // 已被更新的播放请求取代：立即释放，不注册
		return "", errPlaySuperseded
	}
	activeProxy = px
	proxyMu.Unlock()
	return px.URL(), nil
}

// CloseStreamProxy 关闭当前代理（切集/换源时调用），释放缓冲与连接。
func CloseStreamProxy() {
	proxyMu.Lock()
	defer proxyMu.Unlock()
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
		// 按目标 URL 过滤凭据：A 站 Cookie/Authorization 不发给下载目标若是第三方 CDN。
		Header:  sniffer.ScopedHeadersFor(raw, sniffer.GlobalHeaders()),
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
	cancelMediaTask() // HLS/DASH 链路同样接入取消生命周期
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
var audHandle *scene.AudioHandle

func BindVideo(el *scene.Element) { vidHandle = el.GetVideo() }

// BindAudio 绑定同源 audio 节点。video 原语只解 rawvideo 画面、无音频输出，
// 声音由 audio 节点经 ffmpeg 直出平台音频设备；两者控制必须同步。
func BindAudio(el *scene.Element) { audHandle = el.GetAudio() }

func VideoPlay() {
	if vidHandle != nil {
		vidHandle.Play()
	}
	if audHandle != nil {
		audHandle.Play()
	}
}
func VideoPause() {
	if vidHandle != nil {
		vidHandle.Pause()
	}
	if audHandle != nil {
		audHandle.Pause()
	}
}
func VideoReplay() {
	if vidHandle != nil {
		vidHandle.Stop()
		vidHandle.Play()
	}
	if audHandle != nil {
		audHandle.Stop()
		audHandle.Play()
	}
}

// 说明：audio 节点的句柄 audHandle 与 BindAudio 定义在上方 Video ref 区——
// VideoPlay/Pause/Replay/Rate 已内置 audio 同步（统一入口），GX 侧只调 Video*。
// 声音由 Rust 后端把同源 s16le PCM 经 waveOut 播放（新版 ffmpeg 无 wasapi）。

// ---- 进度条 seek ----

// gSeekWin 在 GUI 启动时保存窗口句柄，供进度条点击把 x 坐标换算成 0..1 比例。
var gSeekWin *rb.Window

// VideoSeek 跳到指定秒数（video 原语按 seek-to 重建解码器），并同步 audio 节点，
// 作为 GX 侧 seek 的统一入口。
func VideoSeek(sec float64) {
	if vidHandle != nil {
		vidHandle.Seek(sec)
	}
	if audHandle != nil {
		audHandle.Seek(sec)
	}
}

// VideoSeekAtX 把点击的窗口 x 坐标换算成进度条 0..1 比例：按 testid=seekbar
// 找到进度条布局盒 (bx,bw)，ratio=(x-bx)/bw，钳制到 [0,1]。找不到盒子时回退 0。
func VideoSeekAtX(x float64) float64 {
	w := gSeekWin
	if w == nil {
		return 0
	}
	for _, b := range w.DebugAllBoxes() {
		tid, _ := b["testid"].(string)
		if tid != "seekbar" {
			continue
		}
		bx, _ := b["x"].(float64)
		bw, _ := b["w"].(float64)
		if bw <= 0 {
			return 0
		}
		r := (x - bx) / bw
		if r < 0 {
			r = 0
		}
		if r > 1 {
			r = 1
		}
		return r
	}
	return 0
}

// ---- 离屏 / 启动 ----

func OffscreenMode() bool { return os.Getenv("GX_OFFSCREEN") != "" }

// DemoScenario 离屏截图的错误场景注入：GX_DEMO_SCENARIO=parse_error（解析失败
// 卡片）/ no_result（未发现视频卡片）/ 空 = 默认演示数据。供 UI 错误态截图回归。
func DemoScenario() string { return os.Getenv("GX_DEMO_SCENARIO") }

// ---- 强类型 widget 构造（GX JSX 无法识别外部 Go 包的 struct props，改在 Go 侧构造）----

// Ico 构造内置矢量图标（play/pause/bolt/link/waveform…），替代廉价的字符符号。
// widgets.Icon 走强类型 IconProps：name/color 等字符串字段是 signal.Signal[string]，
// 静态值用 signal.New 构造；parseIconProps 会直接调用 Color()/Tone()，故全部Signal字段须非 nil。
func Ico(name, size, color string) *scene.Instance {
	return widgets.Icon(widgets.IconProps{
		Name:  signal.New(name),
		Size:  size,
		Color: signal.New(color),
		Src:   signal.New(""),
		Tone:  signal.New(""),
	})
}

// IcoPlay / IcoPause 是静态图标实例，供 GX 在播放状态分支里择一渲染
// （图标名在构建期就要确定，不能用信号动态切换）。
func IcoPlay() *scene.Instance  { return Ico("play", "16", "#f5f5f7") }
func IcoPause() *scene.Instance { return Ico("pause", "16", "#f5f5f7") }

// IcoSVG 从原始 SVG 文本构造矢量图标（用于内置图标集没有的主流图标）。
// widgets.Icon 的 src 分支会把 currentColor 替换为 color。
func IcoSVG(svg, size, color string) *scene.Instance {
	return widgets.Icon(widgets.IconProps{
		Src:   signal.New(svg),
		Size:  size,
		Color: signal.New(color),
		Name:  signal.New(""),
		Tone:  signal.New(""),
	})
}

// IcoFullscreen / IcoExitFullscreen 是主流「四角对角箭头」全屏图标的静态实例，
// 供全屏按钮按状态择一渲染（进入=箭头向外，退出=箭头向内）。
func IcoFullscreen() *scene.Instance     { return IcoSVG(svgFullscreenEnter, "15", "#f5f5f7") }
func IcoExitFullscreen() *scene.Instance { return IcoSVG(svgFullscreenExit, "15", "#f5f5f7") }
func IcoAI() *scene.Instance             { return IcoSVG(svgAISparkles, "14", "#f5f5f7") }

// gPlaySec 由 startVideoProgressLoop 每 200ms 写入后端实时播放进度（秒）。
// 变速需要重建解码进程，重建用 spec.seek 旧值；若不变速前先把当前进度写进
// seek-to，切倍速就会跳回开头（实测 00:11→00:01）。用这个缓存锚定当前位置。
var gPlaySec atomic.Value // float64

// gPlayStartNano 记录本轮起播（videoSrc 回投）的墙钟时刻，供起播看门狗判定卡死。
var gPlayStartNano atomic.Int64
var gPlayWatchdogFired atomic.Bool

func markPlayStart() {
	gPlayStartNano.Store(time.Now().UnixNano())
	gPlayWatchdogFired.Store(false)
}

// 起播看门狗：videoSrc 回投后，若 15s 内后端既没出帧（duration 仍 0）也没有
// 明确的 error 事件，判定为卡死，回投超时提示。避免 ffmpeg 静默挂起时黑屏无反馈。
// 由 startVideoProgressLoop 每 200ms 调用。
const playWatchdogMs = 15000

func checkPlayWatchdog(hasVideo bool, duration float64) {
	if !hasVideo {
		gPlayStartNano.Store(0) // video 消失：复位，等下一次出现重新打点
		return
	}
	start := gPlayStartNano.Load()
	if start == 0 {
		// 未显式打点（如 m3u8 直接 videoSrc 路径）：video 节点首次出现即打点。
		gPlayStartNano.Store(time.Now().UnixNano())
		return
	}
	if gPlayWatchdogFired.Load() || duration > 0 {
		return // 已报警或已出帧
	}
	if time.Since(time.Unix(0, start)) < playWatchdogMs*time.Millisecond {
		return
	}
	if !gPlayWatchdogFired.CompareAndSwap(false, true) {
		return
	}
	fmt.Println("[play] 起播看门狗超时 -> 显示提示")
	_ = signal.Safe(func() {
		videoErr("视频长时间未出画面：片源响应过慢或已失效，请重试或换一个片源")
	})
}

func currentPlaySec() float64 {
	if v := gPlaySec.Load(); v != nil {
		if f, ok := v.(float64); ok {
			return f
		}
	}
	return 0
}

// VideoRate 通过 ref 设置倍速（音画同步），同时驱动 video 与 audio 节点。
// 变速前先用实时进度锚定 seek-to：seek-to 与 playback-rate 在同一帧批量提交
// 给后端，只触发一次重建，从原位置继续播放，进度不回退。
func VideoRate(r float64) {
	cur := currentPlaySec()
	if vidHandle != nil {
		if cur > 0 {
			vidHandle.Seek(cur)
		}
		vidHandle.SetPlaybackRate(r)
	}
	if audHandle != nil {
		if cur > 0 {
			audHandle.Seek(cur)
		}
		audHandle.SetPlaybackRate(r)
	}
}

// ---- 播放速率：快放 / 慢放 ----

// rateSteps 是倍速档位：前 3 档慢放（0.25/0.5/0.75×），索引 3 为 1×，
// 其后为快放（1.25/1.5/2/3/4×）。后端 audio 的 atempo 会自动串接滤镜
// 覆盖 0.25~4×，video 按墙钟节拍节流呈现，故两端都支持全档位。
var rateSteps = []float64{0.25, 0.5, 0.75, 1.0, 1.25, 1.5, 2.0, 3.0, 4.0}

// rateStepIdx 当前档位下标，初始 1×（对应 rateSteps[3]）。
var rateStepIdx = 3

// VideoRateStep 按 delta 档位切换倍速并返回新值；越界钳制在两端。
// GX 侧只需把返回值写回 rate signal 即可同步显示，避免 GX 重复实现档位逻辑。
func VideoRateStep(delta int) float64 {
	rateStepIdx += delta
	if rateStepIdx < 0 {
		rateStepIdx = 0
	}
	if rateStepIdx >= len(rateSteps) {
		rateStepIdx = len(rateSteps) - 1
	}
	r := rateSteps[rateStepIdx]
	VideoRate(r)
	return r
}

// VideoRateReset 回到 1× 并返回 1.0。
func VideoRateReset() float64 {
	rateStepIdx = 3
	VideoRate(1.0)
	return 1.0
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

	// GUI 分支：脱离可能继承的控制台（从终端/预览面板启动时会有），消除 CMD 黑框。
	detachConsole()

	// 注入输入框字符 advance 实测值：Input 无显式 font-family，走后端默认 SansSerif
	// （Windows → Segoe UI 13px）。不注入则用 7.15/13 估值，点击定位随列号累计偏移。
	if narrow, wide := rb.MeasureEditorAdvances("", 13); narrow > 0 && wide > 0 {
		widgets.SetInputMetrics(narrow, wide)
	}
	// 注入与渲染同源的逐 rune advance：光标 prefix 宽与超长文本窗口预算共用，
	// 避免固定字宽估算在「留白/溢出」间反复（比例字体字符宽度差异极大）。
	if widths := measureInputRuneWidths(); len(widths) > 0 {
		widgets.SetInputRuneWidths(widths)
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
	gSeekWin = win // 进度条点击按 x 坐标换算 seek 比例
	// 超长文本改用纯 Go rune 窗口截断：循环注入窗口容量（框宽/字宽），
	// 绕开 Rust scroll-left 绘制期平移把文本裁掉的缺陷。
	startInputWindowLoop(appWin, win)
	win.SetDispatcher(func(ev rb.InputEvent) {
		n := func() *scene.Node { return focusedInput(appWin) }
		switch ev.Kind {
		case "ime_commit":
			// Ctrl/Alt 组合键在无 IME 路径下也会回放字符，非真实输入——剪贴板语义在 key 分支处理。
			if strings.Contains(ev.Mods, "ctrl") || strings.Contains(ev.Mods, "alt") {
				widgets.ClearPreedit()
				break
			}
			widgets.ClearPreedit()
			for _, ch := range ev.Text {
				widgets.InputCharAt(n(), ch)
			}
		case "ime_preedit":
			widgets.InputPreedit(n(), ev.Text)
		case "focus":
			widgets.Focus(findNode(appWin, ev.NodeID))
		case "backspace":
			widgets.InputBackspaceAt(n())
		case "key":
			handleInputKey(win, appWin, ev)
		case "pointer_down":
			// 拖选起点：pointer_down 的 node_id 为空，按坐标命中输入框。
			stopDragScroll()
			inputDrag.active = false
			if input, localX, ok := inputAtPointByCoords(win, appWin, float64(ev.X), float64(ev.Y)); ok {
				widgets.SelectAtPoint(input, localX)
				inputDrag.active = true
				inputDrag.input = input
				_, inputDrag.contentL, inputDrag.contentR, inputDrag.textLeft, _ =
					inputDragEdges(win, appWin, float64(ev.X), float64(ev.Y))
			}
		case "pointer_move":
			if inputDrag.active {
				x := float64(ev.X)
				// 指针进入内容区左右边缘时持续滚动窗口、扩展选区；离开则停。
				if inputDrag.contentR > inputDrag.contentL && x <= inputDrag.contentL+dragEdgePx {
					startDragScroll(-1) // 向前（左）滚
				} else if inputDrag.contentR > inputDrag.contentL && x >= inputDrag.contentR-dragEdgePx {
					startDragScroll(1) // 向后（右）滚
				} else {
					startDragScroll(0)
				}
				// 边缘自动滚动期间由 ticker 负责扩展选区，避免这里用"已平移窗口"的
				// localX 覆盖掉滚动产生的 head，造成选区抖动/回退。
				if inputDrag.scrollDir == 0 {
					localX := x - inputDrag.textLeft
					if localX < 0 {
						localX = 0
					}
					widgets.ExtendSelectionToPoint(inputDrag.input, localX)
				}
			}
		case "pointer_up":
			inputDrag.active = false
			stopDragScroll()
			widgets.ClearInputWindowOverride() // 拖选结束：窗口恢复跟随光标
		case "videostate":
			// 后端解码状态：error 表示 ffmpeg 无法打开/解码源。此前该事件被丢弃，
			// 用户看到 videoSrc 已设置但画面一直黑、没有任何反馈。这里回投 videoErr，
			// 由 GX 在舞台覆盖「播放失败 + 重试」，不再对黑屏无从判断。
			if ev.Text == "error" {
				fmt.Println("[play] videostate=error -> 显示播放失败提示")
				_ = signal.Safe(func() {
					videoErr("视频解码失败：片源不可达或格式不受支持，请重试或换一个片源")
				})
			}
		case "videotime":
			// 收到时间更新说明已成功出帧，清掉此前的失败/超时提示（幂等）。
			if videoErr() != "" {
				_ = signal.Safe(func() { videoErr("") })
			}
		case "click":
			if nd := findNode(appWin, ev.NodeID); nd != nil {
				// 点输入框时按 x 定位光标列（字符级），而非恒落末尾。
				if !focusInputAtPoint(win, appWin, nd, float64(ev.X), float64(ev.Y)) {
					widgets.Focus(nd) // 非输入框：保持原有聚焦/失焦语义
				}
				nd.DispatchBubble("onClick", scene.EventContext{
					Raw: "rust-pointer",
					Synthetic: &scene.SyntheticEvent{
						Type: scene.EvClick, NativeName: "onClick",
						Target: nd, CurrentTarget: nd,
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

	// 布局盒 dump（调试）：GX_DUMP_BOXES=1 时启动 6 秒后打印所有带 testid 的
	// 布局盒及控制条区域盒子的精确 x/y/w/h，用于排查按钮形状/位置类问题。
	startBoxDump(appWin, win)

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
			markPlayStart() // 起播看门狗打点（坏源也能触发失败提示）
			_ = signal.Safe(func() {
				videoErr("")
				videoSrc(demoVideo)
				playing(true)
			})
			time.Sleep(600 * time.Millisecond)
			VideoPlay()
		}()
	}
	// 演示自动 seek：GX_SEEK_DEMO 指定时，起播后按逗号分隔的秒数序列自动跳转。
	// 用于真实窗口录屏展示"拖动进度条"效果（无 WM 沙箱下 xdotool 点击会被录屏进程抢占）。
	if seekSpec := os.Getenv("GX_SEEK_DEMO"); seekSpec != "" {
		go func() {
			time.Sleep(4000 * time.Millisecond) // 等起播+首帧
			for _, s := range strings.Split(seekSpec, ",") {
				sec, err := strconv.ParseFloat(strings.TrimSpace(s), 64)
				if err != nil || sec < 0 {
					continue
				}
				fmt.Printf("[seek-demo] -> %.1fs\n", sec)
				VideoSeek(sec) // 视频+音频同时重建解码，保持同步
				_ = signal.Safe(func() { playTime(sec) })
				time.Sleep(6000 * time.Millisecond)
			}
		}()
	}
	// 演示自动变速：GX_RATE_DEMO 指定倍速序列（如 "2,0.5,1"），起播后按序切换，
	// 用于真实窗口录屏验证快放/慢放。走与按钮完全相同的 VideoRateStep 档位路径。
	if rateSpec := os.Getenv("GX_RATE_STEPS"); rateSpec != "" {
		go func() {
			time.Sleep(4000 * time.Millisecond) // 等起播+首帧
			// 先回到 1× 作为基准，再按序列步进（delta = 目标档位 - 当前档位）。
			nearest := func(target float64) int {
				best, bi := 1e9, 3
				for i, s := range rateSteps {
					d := s - target
					if d < 0 {
						d = -d
					}
					if d < best {
						best, bi = d, i
					}
				}
				return bi
			}
			for _, s := range strings.Split(rateSpec, ",") {
				r, err := strconv.ParseFloat(strings.TrimSpace(s), 64)
				if err != nil || r <= 0 {
					continue
				}
				delta := nearest(r) - rateStepIdx
				got := VideoRateStep(delta)
				fmt.Printf("[rate-demo] target=%.2f -> %.2f×\n", r, got)
				_ = signal.Safe(func() { rate(got) })
				time.Sleep(7000 * time.Millisecond)
			}
		}()
	}
	// 录制演示模式：注入完整「已解析 + 播放中 + 剧集列表」状态，
	// 供录屏展示播放网站视频与切集交互（GX_RECORD_DEMO + 样片路径）。
	if RecordDemoMode() {
		go func() {
			time.Sleep(800 * time.Millisecond)
			RecordDemoInit()
			// GX_AI_DEMO=1：录制模式下自动触发一次 AI 超分，用于验证按钮→探测→
			// 进度→切换的完整 UI 链路。仅演示钩子，正常启动不生效。
			if os.Getenv("GX_AI_DEMO") == "1" {
				time.Sleep(1200 * time.Millisecond)
				StartAIUpscale()
			}
		}()
	}
	handle.Run()
}

// startVideoProgressLoop 常驻轮询 video 节点的实时播放状态，回投 playTime/playDuration。
// video 节点是运行时按 videoSrc 条件创建的，故每次循环都重新查找其 NodeID。
// 同时做播放中缓冲检测：playing 且进度停滞超过阈值（未到片尾）→ buffering(true)，
// 画面恢复前进立即复位——拖 seek 后解码重建、预取跟不上的卡顿都有中央缓冲胶囊反馈。
func startVideoProgressLoop(a *app.App, win *rb.Window) {
	go func() {
		ticker := time.NewTicker(200 * time.Millisecond)
		defer ticker.Stop()
		var lastSec float64
		var stallSince time.Time
		var lastBuf bool
		for range ticker.C {
			if a == nil || a.Instance() == nil || win == nil {
				continue
			}
			id := findVideoNodeID(a.Instance().Root())
			if id == scene.NoNode {
				_ = signal.Safe(func() {
					playTime(0)
					playDuration(0)
					if lastBuf {
						lastBuf = false
						buffering(false)
					}
				})
				continue
			}
		st, ok := win.VideoState(id)
		if !ok {
			continue
		}
		gPlaySec.Store(st.CurrentTime) // 供变速锚定当前进度（避免切倍速跳回开头）
		checkPlayWatchdog(true, st.Duration)
		// ---- 播放中缓冲检测 ----
		// 前进判定留 20ms 容差（200ms 轮询粒度 + 解码抖动）；片尾 0.5s 内的
		// 停滞是正常等 EOS，不算缓冲；暂停（playing=false）恒不复位也恒不亮。
		buf := false
		advancing := st.CurrentTime > lastSec+0.02
		lastSec = st.CurrentTime
		if playing() && st.Duration > 0 && st.CurrentTime < st.Duration-0.5 {
			if !advancing {
				if stallSince.IsZero() {
					stallSince = time.Now()
				}
				buf = time.Since(stallSince) >= 800*time.Millisecond
			} else {
				stallSince = time.Time{}
			}
		} else {
			stallSince = time.Time{}
		}
		_ = signal.Safe(func() {
			playTime(st.CurrentTime)
			playDuration(st.Duration)
			if buf != lastBuf {
				lastBuf = buf
				buffering(buf) // 只在状态翻转时投递，避免 200ms 一次的无谓重建
			}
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
		lastFS := fullscreenState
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
			fs := fullscreenState
			// 全屏切换即使窗口逻辑尺寸恰好不变，也要重算视频尺寸（chrome 归零）。
			if w == lastW && h == lastH && fs == lastFS {
				continue
			}
			lastW, lastH, lastFS = w, h, fs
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

// startBoxDump 布局盒调试 dump：GX_DUMP_BOXES=1 时，启动 6 秒后把所有带
// testid 的盒子，以及控制条区域（左下角）的盒子打印到 stdout，一次性退出。
// 用于排查「按钮不是正圆」「控件被压扁」这类渲染形状问题——比截图像素分析准。
func startBoxDump(appInst *app.App, win *rb.Window) {
	// GX_PERF_DUMP=1：播放期间周期导出渲染线程帧成本（GX_INSPECT=1 采集）。
	// cpu_ms=每帧布局+GpuFrame 构建+文本整形耗时；interval=帧间隔（1000/interval≈FPS）。
	if os.Getenv("GX_PERF_DUMP") != "" {
		go func() {
			time.Sleep(6 * time.Second)
			for i := 0; i < 40; i++ {
				if win == nil {
					return
				}
				raw := win.DebugPerf(30)
				if raw == "" {
					time.Sleep(3 * time.Second)
					continue
				}
				fmt.Printf("PERF#%d %s\n", i, raw)
				time.Sleep(3 * time.Second)
			}
		}()
	}
	if os.Getenv("GX_DUMP_BOXES") == "" {
		return
	}
	go func() {
		time.Sleep(4 * time.Second)
		for i := 0; i < 8; i++ {
			if win == nil {
				return
			}
			wsz, hsz := win.DebugWindowSize()
			fmt.Printf("==== BOX DUMP #%d win=%dx%d ====\n", i, wsz, hsz)
			// video 节点 + 解码器状态：判断全屏重建后解码是否存活。
			if appInst != nil && appInst.Instance() != nil {
				id := findVideoNodeID(appInst.Instance().Root())
				if id == scene.NoNode {
					fmt.Println("  video node: NOT FOUND in tree")
				} else if st, ok := win.VideoState(id); ok {
					fmt.Printf("  video node id=%d state: t=%.2f dur=%.2f\n",
						id, st.CurrentTime, st.Duration)
				} else {
					fmt.Printf("  video node id=%d state: NOT AVAILABLE\n", id)
				}
			}
			for _, b := range win.DebugAllBoxes() {
				tid, _ := b["testid"].(string)
				if tid == "" {
					continue
				}
				x, _ := b["x"].(float64)
				y, _ := b["y"].(float64)
				w, _ := b["w"].(float64)
				h, _ := b["h"].(float64)
				fmt.Printf("  testid=%-12s x=%-7.1f y=%-7.1f w=%-6.1f h=%-6.1f\n", tid, x, y, w, h)
			}
			time.Sleep(3 * time.Second)
		}
	}()
}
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

// handleInputKey 处理输入框的键盘编辑：剪贴板快捷键、全选、方向键/Home/End/Delete。
// 后端 key 事件 Text 为键名（"ArrowLeft"/"Home"/"a"…），Mods 为 "ctrl+shift+…" 子串，
// 长按 repeat 忽略（方向键重复移动仍有意义，故方向键不忽略 repeat）。
func handleInputKey(win *rb.Window, a *app.App, ev rb.InputEvent) {
	ctrl := strings.Contains(ev.Mods, "ctrl")
	shift := strings.Contains(ev.Mods, "shift")
	key := ev.Text

	// 全屏切换（ESC 被后端硬编码为退出应用，F11 用于全屏）。只响应按下沿。
	if key == "F11" && ev.Event != "repeat" {
		on := ToggleFullscreen()
		_ = signal.Safe(func() { fullscreen(on) })
		return
	}

	n := focusedInput(a)
	if n == nil {
		return
	}

	if ctrl && ev.Event != "repeat" {
		switch strings.ToLower(key) {
		case "a":
			widgets.SelectAllInput(inputValueOf(n)) // Ctrl+A 全选
			return
		case "c":
			// 有选区复制选区，否则复制整段（保持旧行为）。
			sel := widgets.SelectedText(inputValueOf(n))
			if sel == "" {
				sel = inputValueOf(n)
			}
			rb.ClipboardSet(sel)
			return
		case "x":
			sel := widgets.SelectedText(inputValueOf(n))
			if sel == "" {
				sel = inputValueOf(n)
			}
			rb.ClipboardSet(sel)
			if widgets.HasSelection() {
				widgets.DeleteSelection(n)
			} else {
				setInputText(n, "")
				widgets.UnpinCaret()
			}
			return
		case "v":
			if clip := rb.ClipboardGet(); clip != "" {
				widgets.InputPasteAt(n, clip) // 有选区则替换选区
			}
			return
		}
	}

	// 方向键 / Home / End：移动光标；Shift 组合扩展选区。
	switch key {
	case "ArrowLeft", "Left":
		widgets.MoveCaret(n, -1, shift)
	case "ArrowRight", "Right":
		widgets.MoveCaret(n, 1, shift)
	case "Home":
		widgets.MoveCaretTo(n, 0, shift)
	case "End":
		widgets.MoveCaretTo(n, len([]rune(inputValueOf(n))), shift)
	case "Delete":
		widgets.InputDeleteAt(n)
	default:
		return
	}
}

func focusedInput(a *app.App) *scene.Node {
	if a == nil || a.Instance() == nil {
		return nil
	}
	return widgets.FocusedInputIn(a.Instance().Root())
}

// focusInputAtPoint 处理输入框的字符级点击定位。
//
// 命中节点 n 可能是 input 内的 span（文本/光标），需向上找到 input 祖先；
// 用最近一帧 DebugAllBoxes 的盒模型把绝对 x 换算成「文本内容起点」的局部 x
// （扣 padding-left / border-left / 可选前置图标宽度），再交给 widgets.FocusAt。
// 返回是否命中输入框（非输入框由调用方走默认 Focus 语义）。
func focusInputAtPoint(win *rb.Window, a *app.App, hit *scene.Node, x, y float64) bool {
	input, localX, ok := inputPointLoc(win, a, hit, x, y)
	if !ok {
		return false
	}
	return widgets.FocusAt(input, localX)
}

// inputPointLoc 把屏幕点击点换算成 (输入框节点, 文本起点局部 x)。
// 供点击定位与拖选共用：扣 padding/border/icon，保证两处口径一致。
func inputPointLoc(win *rb.Window, a *app.App, hit *scene.Node, x, y float64) (*scene.Node, float64, bool) {
	if hit == nil || a == nil || a.Instance() == nil {
		return nil, 0, false
	}
	root := a.Instance().Root()
	input := inputAncestorOf(root, hit)
	if input == nil {
		return nil, 0, false
	}
	localX := x
	// 从后端最近一帧盒模型拿输入框左边缘与 padding，换算文本起点。
	// DebugAllBoxes 每次指针事件调用一次，开销可忽略。
	for _, b := range win.DebugAllBoxes() {
		if kind, _ := b["kind"].(string); kind != "input" {
			continue
		}
		bx, _ := toFloat(b["x"])
		by, _ := toFloat(b["y"])
		bw, _ := toFloat(b["w"])
		bh, _ := toFloat(b["h"])
		if x < bx || x > bx+bw || y < by || y > by+bh {
			continue
		}
		padLeft, borderLeft := 0.0, 0.0
		if pad, ok := b["padding"].([]any); ok && len(pad) == 4 {
			padLeft, _ = toFloat(pad[3]) // [top,right,bottom,left]
		}
		if bd, ok := b["border"].([]any); ok && len(bd) == 4 {
			borderLeft, _ = toFloat(bd[3])
		}
		localX = inputLocalX(x, bx, padLeft, borderLeft, widgets.InputHasIcon(input))
		break
	}
	if localX < 0 {
		localX = 0
	}
	return input, localX, true
}

// inputDrag 跟踪一次拖选：按下落在输入框内时记下锚点，move 扩展选区，松开结束。
// 指针停在输入框左右边缘时，scrollTicker 持续经 signal.Safe 调 widgets 滚动
// 窗口并扩展选区，使超长文本也能选中窗口外的内容。
var inputDrag struct {
	active    bool
	id        string
	input     *scene.Node // 当前拖选的输入框节点
	contentL  float64     // 内容区左边界（屏幕坐标）
	contentR  float64     // 内容区右边界（屏幕坐标）
	textLeft  float64     // 文本内容起点 x（屏幕坐标）
	stopCh    chan struct{}
	scrollDir int
}

const dragEdgePx = 14.0 // 距内容区边缘多少像素内触发自动滚动
const dragStepRune = 2  // 每次滚动的 rune 步长
const dragTickMs = 40   // 自动滚动间隔

// stopDragScroll 停止边缘自动滚动 ticker（在 UI 线程调用）。
func stopDragScroll() {
	if inputDrag.stopCh != nil {
		close(inputDrag.stopCh)
		inputDrag.stopCh = nil
	}
	inputDrag.scrollDir = 0
}

// startDragScroll 按 dir 启动/切换边缘自动滚动（-1 向前/左，+1 向后/右，0 停止）。
// 需在 UI 线程调用；ticker 内经 signal.Safe 把滚动写回 UI 线程。
func startDragScroll(dir int) {
	if inputDrag.scrollDir == dir {
		return
	}
	stopDragScroll()
	inputDrag.scrollDir = dir
	if dir == 0 || inputDrag.input == nil {
		return
	}
	ch := make(chan struct{})
	inputDrag.stopCh = ch
	input := inputDrag.input
	d := dir
	go func() {
		ticker := time.NewTicker(dragTickMs * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-ch:
				return
			case <-ticker.C:
				_ = signal.Safe(func() {
					// 只处理当前仍生效的这一轮滚动，避免旧 ticker 的迟到投递改状态。
					if inputDrag.scrollDir != d || inputDrag.stopCh != ch {
						return
					}
					if !widgets.ScrollSelectionWindow(inputValueOf(input), d, dragStepRune) {
						stopDragScroll() // 已滚到文本端点
					}
				})
			}
		}
	}()
}

// inputDragEdges 返回命中输入框的内容区屏幕左右边界、文本起点 x 与节点。
// 边界判定放宽 slop，便于拖选时指针略微移出输入框仍继续自动滚动。
func inputDragEdges(win *rb.Window, a *app.App, x, y float64) (input *scene.Node, contentL, contentR, textLeft float64, ok bool) {
	const slop = 24.0
	for _, b := range win.DebugAllBoxes() {
		if kind, _ := b["kind"].(string); kind != "input" {
			continue
		}
		bx, _ := toFloat(b["x"])
		by, _ := toFloat(b["y"])
		bw, _ := toFloat(b["w"])
		bh, _ := toFloat(b["h"])
		if x < bx-slop || x > bx+bw+slop || y < by-slop || y > by+bh+slop {
			continue
		}
		if a != nil && a.Instance() != nil {
			input = widgets.FocusedInputIn(a.Instance().Root())
		}
		if input == nil {
			props, _ := b["props"].(map[string]any)
			iid, _ := props["gx-input-id"].(string)
			if a != nil && a.Instance() != nil && iid != "" {
				input = findNodeIn(a.Instance().Root(), iid)
			}
		}
		if input == nil {
			continue
		}
		padL, padR, bdL, bdR := 0.0, 0.0, 0.0, 0.0
		if pad, ok2 := b["padding"].([]any); ok2 && len(pad) == 4 {
			padL, _ = toFloat(pad[3])
			padR, _ = toFloat(pad[1])
		}
		if bd, ok2 := b["border"].([]any); ok2 && len(bd) == 4 {
			bdL, _ = toFloat(bd[3])
			bdR, _ = toFloat(bd[1])
		}
		contentL = bx + padL + bdL
		contentR = bx + bw - padR - bdR
		textLeft = contentL
		if widgets.InputHasIcon(input) {
			textLeft += 15
		}
		return input, contentL, contentR, textLeft, true
	}
	return nil, 0, 0, 0, false
}

// inputAtPointByCoords 纯坐标命中输入框：pointer_down/move 的 node_id 为空，
// 只能从 DebugAllBoxes 的盒模型反查。返回 (输入框节点, 局部 x, 是否命中)。
func inputAtPointByCoords(win *rb.Window, a *app.App, x, y float64) (*scene.Node, float64, bool) {
	for _, b := range win.DebugAllBoxes() {
		if kind, _ := b["kind"].(string); kind != "input" {
			continue
		}
		bx, _ := toFloat(b["x"])
		by, _ := toFloat(b["y"])
		bw, _ := toFloat(b["w"])
		bh, _ := toFloat(b["h"])
		if x < bx || x > bx+bw || y < by || y > by+bh {
			continue
		}
		// 优先用当前焦点输入框（拖选必然发生在已聚焦的输入框上）；
		// 其次才按 props.gx-input-id 反查，避免 box.props 结构差异导致命中失败。
		var input *scene.Node
		if a != nil && a.Instance() != nil {
			input = widgets.FocusedInputIn(a.Instance().Root())
		}
		if input == nil {
			props, _ := b["props"].(map[string]any)
			iid, _ := props["gx-input-id"].(string)
			if a != nil && a.Instance() != nil && iid != "" {
				input = findNodeIn(a.Instance().Root(), iid)
			}
		}
		if input == nil {
			continue
		}
		padLeft, borderLeft := 0.0, 0.0
		if pad, ok := b["padding"].([]any); ok && len(pad) == 4 {
			padLeft, _ = toFloat(pad[3])
		}
		if bd, ok := b["border"].([]any); ok && len(bd) == 4 {
			borderLeft, _ = toFloat(bd[3])
		}
		localX := inputLocalX(x, bx, padLeft, borderLeft, widgets.InputHasIcon(input))
		if localX < 0 {
			localX = 0
		}
		return input, localX, true
	}
	return nil, 0, false
}

// inputAncestorOf 从 root 里找 hit 所在的 input 祖先（hit 自身或包含 hit 的 input 节点）。
func inputAncestorOf(root, hit *scene.Node) *scene.Node {
	if root == nil || hit == nil {
		return nil
	}
	var found *scene.Node
	var walk func(*scene.Node) bool
	walk = func(n *scene.Node) bool {
		if found != nil {
			return true
		}
		if widgets.IsInput(n) && containsNode(n, hit) {
			found = n
			return true
		}
		for _, c := range n.Children {
			if walk(c) {
				return true
			}
		}
		return false
	}
	walk(root)
	return found
}

func containsNode(root, target *scene.Node) bool {
	if root == nil {
		return false
	}
	if root == target {
		return true
	}
	for _, c := range root.Children {
		if containsNode(c, target) {
			return true
		}
	}
	return false
}

// inputLocalX 把绝对点击 x 换算成输入框「文本内容起点」的局部 x。
// 扣左边缘、padding-left、border-left，以及可选前置图标（15px + 与文本间距）。
func inputLocalX(absX, boxX, padLeft, borderLeft float64, hasIcon bool) float64 {
	left := boxX + padLeft + borderLeft
	if hasIcon {
		left += 15
	}
	if x := absX - left; x > 0 {
		return x
	}
	return 0
}

func toFloat(v any) (float64, bool) {
	switch x := v.(type) {
	case float64:
		return x, true
	case float32:
		return float64(x), true
	case int:
		return float64(x), true
	}
	return 0, false
}

// inputValueOf 读输入框节点当前 value（Input 模板写回根 Props["value"]）。
func inputValueOf(n *scene.Node) string {
	if n == nil || n.Props == nil {
		return ""
	}
	v, _ := n.Props["value"].(string)
	return v
}

// setInputText 直接派发 onInput 把输入框文本整体置为 v（与 widgets 内部
// dispatchText 同一事件口径；粘贴/剪切走这里一次派发，避免逐 rune 多次渲染）。
func setInputText(n *scene.Node, v string) {
	if n == nil {
		return
	}
	fn, ok := n.Handler("onInput").(scene.Handler)
	if !ok {
		return
	}
	fn(scene.EventContext{
		Synthetic: &scene.SyntheticEvent{
			Type: scene.EvInput, NativeName: "onInput", Target: n,
			Data: map[string]any{"text": v},
		},
	})
}

// inputBoxWidth 从最近一帧盒模型取输入框宽度（布局稳定，宽度基本恒定）。
func inputBoxWidth(win *rb.Window) float64 {
	for _, b := range win.DebugAllBoxes() {
		if kind, _ := b["kind"].(string); kind == "input" {
			w, _ := toFloat(b["w"])
			if w > 0 {
				return w
			}
		}
	}
	return 0
}

// inputDebugOn / inputDebugLog：GX_INPUT_DEBUG 开启时把输入诊断写文件
// （GUI 子系统无 stderr）。
func inputDebugOn() bool { return os.Getenv("GX_INPUT_DEBUG") != "" }

func inputDebugLog(s string) {
	if f, err := os.OpenFile("input-debug.log", os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644); err == nil {
		fmt.Fprintln(f, s)
		f.Close()
	}
}

// startInputWindowLoop 常驻把输入框「内容区像素预算」注入 widgets。
// 超长文本用纯 Go rune 窗口截断（显示光标附近的子串），代替 Rust 后端
// scroll-left 绘制期平移——后者会把整段文本判到裁剪区外导致输入框空白。
//
// 关键：窗口只按「字符数 × 固定字宽」估算是根治不了留白/溢出的——比例字体下
// 字符宽度差异极大（'1'=7px、'i'=3px、'W'=12px），估大留白、估小溢出，用户
// 反复反馈。改为注入真实内容区像素宽，widgets 用 GDI 实测的逐 rune advance
// 累加来截断，显示宽度恒 <= 预算：既不提前截断留白，也不挤出边框。
func startInputWindowLoop(a *app.App, win *rb.Window) {
	go func() {
		ticker := time.NewTicker(200 * time.Millisecond)
		defer ticker.Stop()
		lastBudget := 0.0
		for range ticker.C {
			if a == nil || a.Instance() == nil || win == nil {
				continue
			}
			boxW := inputBoxWidth(win)
			if boxW <= 0 {
				continue
			}
			// 内容区 = 盒宽 - padding(6*2) - border(1*2)，再留 2px 给光标，
			// 避免末尾字符被光标/圆角裁到边框外。
			budget := boxW - 14 - 2
			if budget < 8 {
				budget = 8
			}
			if budget != lastBudget {
				widgets.SetInputBudgetPx(budget)
				lastBudget = budget
				if inputDebugOn() {
					inputDebugLog(fmt.Sprintf("window budget=%.1f boxW=%.1f", budget, boxW))
				}
			}
		}
	}()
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
		App:         "vidpeek",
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
