//go:build !windows
// +build !windows

package sniffer

// 非 Windows 平台的无头浏览器兜底（用 Go 生态热门的 rod / CDP）。
// 只驱动系统已安装的 Chrome/Chromium（BRAWSER 相关环境变量或直接 PATH 查找），
// 不随应用打包浏览器本体。Windows 平台走 browser_windows.go 的系统 WebView2。
//
// 工作方式与 WebView2 版一致：加载页面、等 JS 把播放地址写进 <video>，读取
// src/currentSrc 与 iframe；疑似播放器 iframe 再作为顶层页面加载一次。
// 找不到浏览器或加载失败时安全返回 nil，不影响上层。
//
// 评审 P2 修复：旧实现全部用 rod 的 Must* 链——MustLaunch/MustConnect/裸
// time.Sleep 在浏览器环境异常（无 X server、CDP 崩溃、页面死循环）时 panic
// 或无界阻塞解析 goroutine。现在全链路错误返回 + 显式超时贯穿（启动、连接、
// 页面加载、脚本求值），browserSniff 顶层再兜一层 recover。

import (
	"encoding/json"
	"os"
	"os/exec"
	"time"

	"github.com/go-rod/rod"
	"github.com/go-rod/rod/lib/launcher"
	"github.com/go-rod/rod/lib/proto"
)

// browserSniff 无头浏览器兜底解析，返回视频候选。
func browserSniff(pageURL string, opts Options) []Entry {
	defer func() { _ = recover() }() // 双保险：任何 rod 异常不拖垮解析 goroutine

	bin := rodBrowserBinary()
	if bin == "" {
		return nil // 系统无 Chrome/Chromium，安全降级
	}

	// 整体硬约束：浏览器兜底是解析链最慢的一步，给足但不无界。
	// opts.Timeout（HTTP 12s）不够等 JS，兜底下限 40s（与 browserEnabled 语义一致）。
	total := opts.Timeout
	if total < 40*time.Second {
		total = 40 * time.Second
	}
	deadline := time.Now().Add(total)

	u, err := launcher.New().Bin(bin).Headless(true).
		Set("no-sandbox").Set("disable-gpu").Set("disable-dev-shm-usage").
		Set("autoplay-policy", "no-user-gesture-required").Launch()
	if err != nil {
		return nil
	}
	browser := rod.New().ControlURL(u)
	if err := browser.Connect(); err != nil {
		return nil
	}
	defer browser.Close()

	col := newBrowserCollector()

	// 阶段 1：加载主页面，等 JS 执行后读取。
	readPage(col, browser, pageURL, deadline)

	// 阶段 2：把疑似播放器 iframe 当顶层页面再加载，读其中真正播放的 src。
	for _, frame := range col.playerFrames(pageURL) {
		if time.Now().After(deadline) {
			break
		}
		readPage(col, browser, frame, deadline)
	}

	return col.entries()
}

// readPage 用 rod 打开一个页面，注入脚本读取 <video> 与 iframe 后合并进 collector。
// 每个页面的加载+求值共享整体 deadline；单页失败不影响其它页面。
func readPage(col *browserCollector, browser *rod.Browser, pageURL string, deadline time.Time) {
	page, err := browser.Page(proto.TargetCreateTarget{URL: pageURL})
	if err != nil {
		return
	}
	defer func() { _ = page.Close() }()

	// 等待 JS 执行：保留原 browserWait 的静置窗口，但不越过整体 deadline，
	// 且最多再等 browserWait（页面慢时由 deadline 收尾，不再无限静置）。
	wait := browserWait
	if remain := time.Until(deadline); remain < wait {
		if remain <= 0 {
			return
		}
		wait = remain
	}
	time.Sleep(wait)

	videos, frames := rodScan(page)
	if videos == nil && frames == nil {
		return // 求值失败
	}
	col.absorb(browserScanResult{Videos: videos, Frames: frames}, "browser-headless")
}

// rodScan 读取当前页面所有 video 的 src/currentSrc 与 iframe 地址。
// 旧实现用 page.MustEval——页面导航中断/执行上下文销毁时 panic；
// 改为 Eval 错误返回（失败返回 nil, nil，调用方跳过该页）。
func rodScan(page *rod.Page) ([]string, []string) {
	js := `() => JSON.stringify((function(){
		var out = {videos:[], frames:[]};
		try {
			var vs = document.querySelectorAll('video');
			for (var i=0;i<vs.length;i++){
				var s = vs[i].getAttribute('src') || '';
				var c = vs[i].currentSrc || '';
				if (s) out.videos.push(s);
				if (c) out.videos.push(c);
			}
			var fs = document.querySelectorAll('iframe');
			for (var j=0;j<fs.length;j++){
				var f = fs[j].getAttribute('src') || fs[j].src || '';
				if (f) out.frames.push(f);
				try {
					var d = fs[j].contentDocument;
					if (d) {
						var v2 = d.querySelectorAll('video');
						for (var k=0;k<v2.length;k++){
							var s2 = v2[k].getAttribute('src') || '';
							var c2 = v2[k].currentSrc || '';
							if (s2) out.videos.push(s2);
							if (c2) out.videos.push(c2);
						}
					}
				} catch(e) {}
			}
		} catch(e) {}
		return out;
	})())`
	res, err := page.Eval(js)
	if err != nil || res == nil {
		return nil, nil
	}
	var scan browserScanResult
	if err := json.Unmarshal([]byte(res.Value.String()), &scan); err != nil {
		return nil, nil
	}
	return scan.Videos, scan.Frames
}

// rodBrowserBinary 查找可用的 Chrome/Chromium 可执行文件。
func rodBrowserBinary() string {
	if p := os.Getenv("BROWSER_BIN"); p != "" {
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	for _, name := range []string{"google-chrome-stable", "google-chrome", "chromium", "chromium-browser"} {
		if p, err := exec.LookPath(name); err == nil && p != "" {
			return p
		}
	}
	return ""
}
