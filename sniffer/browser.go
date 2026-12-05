package sniffer

// 浏览器兜底解析：用 headless Chromium 真正加载页面，等 JS 执行完（很多站点用 JS
// 动态解密出播放地址），再读取 <video> 的 src/currentSrc 与媒体网络请求。
// 这是站点无关的通用兜底——不依赖任何站点特定的解密规则。
//
// 依赖：系统安装 Chrome/Chromium，或设置 BROWSER_BIN 指向可执行文件。
// 默认关闭（启动浏览器较慢），通过 WithBrowser(opts) 或 GX_SNIFF_BROWSER=1 开启。

import (
	"context"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/chromedp/cdproto/network"
	"github.com/chromedp/chromedp"
)

// browserWait 页面加载后等待 JS 执行/开始播放的时间。
const browserWait = 8 * time.Second

// browserSniff 返回浏览器兜底解析到的视频候选。
// 找不到浏览器或加载失败时安全返回 nil，不影响上层。
//
// 两阶段：
//  1. 加载主页面，读取同源 video.src 与媒体网络请求，并收集页面里的 iframe URL；
//  2. 对疑似播放器的 iframe（跨域、同源读不到内部 video），把它当顶层页面再加载一次，
//     读取其中真正播放的 video.src —— 这是「内嵌网页等几秒看 video 标签」的核心。
func browserSniff(pageURL string, opts Options) []Entry {
	bin := browserBinary()
	if bin == "" {
		return nil
	}
	allocOpts := append(chromedp.DefaultExecAllocatorOptions[:],
		chromedp.ExecPath(bin),
		chromedp.Flag("headless", true),
		chromedp.Flag("no-sandbox", true),
		chromedp.Flag("disable-gpu", true),
		chromedp.Flag("disable-dev-shm-usage", true),
		chromedp.Flag("autoplay-policy", "no-user-gesture-required"),
		chromedp.Flag("mute-audio", true),
	)
	allocCtx, cancel := chromedp.NewExecAllocator(context.Background(), allocOpts...)
	defer cancel()
	ctx, cancelCtx := chromedp.NewContext(allocCtx)
	defer cancelCtx()

	timeout := browserWait*3 + 30*time.Second
	if opts.Timeout > 0 && opts.Timeout > browserWait {
		timeout = opts.Timeout + 2*browserWait
	}
	taskCtx, cancelTask := context.WithTimeout(ctx, timeout)
	defer cancelTask()

	// seen 收集所有视频候选；源标记便于区分来源。
	var mu sync.Mutex
	seen := map[string]string{}
	add := func(raw, source string) {
		raw = strings.TrimSpace(raw)
		if raw == "" || strings.HasPrefix(raw, "blob:") || strings.HasPrefix(raw, "data:") {
			return
		}
		lower := strings.ToLower(raw)
		if !isVideoLike(raw) && !strings.Contains(lower, "mime_type=video") &&
			!strings.Contains(lower, "m3u8") {
			return
		}
		mu.Lock()
		if _, ok := seen[raw]; !ok {
			seen[raw] = source
		}
		mu.Unlock()
	}

	// 媒体网络请求（覆盖 hls.js MediaSource 场景，此时 video.src 是 blob:）。
	chromedp.ListenTarget(ctx, func(ev interface{}) {
		e, ok := ev.(*network.EventRequestWillBeSent)
		if !ok {
			return
		}
		rt := string(e.Type)
		u := e.Request.URL
		var ct string
		if v, ok := e.Request.Headers["Content-Type"]; ok {
			ct, _ = v.(string)
		}
		if strings.Contains(rt, "Media") || strings.Contains(ct, "video") ||
			strings.Contains(u, "mime_type=video") {
			add(u, "browser-network")
		}
	})

	// 读取当前页面所有 video 的 src/currentSrc；同时收集 iframe URL。
	readJS := `(function(){var out={videos:[],frames:[]};
		var vs=document.querySelectorAll('video');
		for(var i=0;i<vs.length;i++){out.videos.push(vs[i].getAttribute('src')||'',vs[i].currentSrc||'');}
		var fs=document.querySelectorAll('iframe');
		for(var j=0;j<fs.length;j++){try{var d=fs[j].contentDocument;
			if(d){var vs2=d.querySelectorAll('video');for(var k=0;k<vs2.length;k++){out.videos.push(vs2[k].getAttribute('src')||'',vs2[k].currentSrc||'');}}
			if(fs[j].src){out.frames.push(fs[j].src);}}catch(e){if(fs[j].src){out.frames.push(fs[j].src);}}}
		return out;})()`

	type pageInfo struct {
		Videos []string `json:"videos"`
		Frames []string `json:"frames"`
	}

	// 阶段 1：主页面。
	var info pageInfo
	err := chromedp.Run(taskCtx,
		network.Enable(),
		chromedp.Navigate(pageURL),
		chromedp.Sleep(browserWait),
		chromedp.Evaluate(readJS, &info),
	)
	for _, v := range info.Videos {
		add(v, "browser-video")
	}

	// 阶段 2：把疑似播放器的 iframe 当顶层页面再加载。
	// 复用同一 taskCtx 的 page target（同一 context 内 Navigate 会切到新页面）。
	pageBase, _ := urlParseBase(pageURL)
	for _, frame := range info.Frames {
		abs := resolveURL(pageBase, frame)
		if abs == "" || !isPlayerFrame(abs) {
			continue
		}
		var finfo pageInfo
		ferr := chromedp.Run(taskCtx,
			chromedp.Navigate(abs),
			chromedp.Sleep(browserWait),
			chromedp.Evaluate(readJS, &finfo),
		)
		for _, v := range finfo.Videos {
			add(v, "browser-iframe")
		}
		if ferr != nil && len(seen) == 0 {
			continue
		}
	}
	if err != nil && len(seen) == 0 {
		return nil
	}

	out := make([]Entry, 0, len(seen))
	for raw, src := range seen {
		format := formatOf(raw)
		if format == "" {
			format = "mp4"
		}
		out = append(out, Entry{URL: raw, Format: format, Source: src, Label: labelOf(raw)})
	}
	return out
}

// isPlayerFrame 判断 iframe 是否像播放器页（值得作为顶层再加载）。
func isPlayerFrame(raw string) bool {
	lower := strings.ToLower(raw)
	for _, k := range []string{"/player/", "player?", "v2player", "m3u8", "play.php", "video"} {
		if strings.Contains(lower, k) {
			return true
		}
	}
	return false
}

// urlParseBase 解析页面 URL 为 *url.URL，供 resolveURL 用。
func urlParseBase(raw string) (*url.URL, error) {
	return url.Parse(raw)
}

// browserBinary 查找可用的 Chromium/Chrome 可执行文件。
func browserBinary() string {
	if p := os.Getenv("BROWSER_BIN"); p != "" {
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	for _, name := range []string{
		"google-chrome-stable", "google-chrome", "chromium", "chromium-browser",
	} {
		if p, err := exec.LookPath(name); err == nil && p != "" {
			return p
		}
	}
	return ""
}

// browserEnabled 是否启用浏览器兜底（默认关闭，避免每次都启动浏览器）。
func browserEnabled(opts Options) bool {
	if os.Getenv("GX_SNIFF_BROWSER") == "1" {
		return true
	}
	return opts.Browser
}

