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

import (
	"encoding/json"
	"os"
	"os/exec"
	"time"

	"github.com/go-rod/rod"
	"github.com/go-rod/rod/lib/launcher"
)

// browserSniff 无头浏览器兜底解析，返回视频候选。
func browserSniff(pageURL string, opts Options) []Entry {
	bin := rodBrowserBinary()
	if bin == "" {
		return nil // 系统无 Chrome/Chromium，安全降级
	}

	u := launcher.New().Bin(bin).Headless(true).
		Set("no-sandbox").Set("disable-gpu").Set("disable-dev-shm-usage").
		Set("autoplay-policy", "no-user-gesture-required").MustLaunch()
	browser := rod.New().ControlURL(u).MustConnect()
	defer browser.MustClose()

	col := newBrowserCollector()

	// 阶段 1：加载主页面，等 JS 执行后读取。
	readPage(col, browser, pageURL)

	// 阶段 2：把疑似播放器 iframe 当顶层页面再加载，读其中真正播放的 src。
	for _, frame := range col.playerFrames(pageURL) {
		readPage(col, browser, frame)
	}

	return col.entries()
}

// readPage 用 rod 打开一个页面，注入脚本读取 <video> 与 iframe 后合并进 collector。
func readPage(col *browserCollector, browser *rod.Browser, pageURL string) {
	defer func() { _ = recover() }() // 单个页面失败不影响其它页面
	page := browser.MustPage(pageURL)
	defer page.MustClose()
	time.Sleep(browserWait)
	videos, frames := rodScan(page)
	col.absorb(browserScanResult{Videos: videos, Frames: frames}, "browser-headless")
}

// rodScan 读取当前页面所有 video 的 src/currentSrc 与 iframe 地址。
// rod 的 Eval 可同步取回 JSON 字符串，直接 unmarshal。
// 注：结果与 browserScanScript 保持一致（含同源 iframe 内的 video）。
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
	res := page.MustEval(js).String()
	var scan browserScanResult
	if err := json.Unmarshal([]byte(res), &scan); err != nil {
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
