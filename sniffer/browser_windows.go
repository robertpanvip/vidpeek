//go:build windows
// +build windows

package sniffer

// WebView2 兜底嗅探器（Windows 专用）。
// 用系统自带的 Edge WebView2 Runtime，应用不打包 Chromium —— 只内嵌一个几百 KB
// 的 WebView2Loader，浏览器本体复用系统组件，因此不会增大安装包体积。
//
// 工作方式：创建一个隐藏窗口，注入脚本读取 <video>.src/currentSrc 与 iframe，
// 脚本通过 window.vidpeekReport(...)（Bind 的 RPC 回调）把结果投回 Go；疑似
// 播放器 iframe 再作为顶层页面 Navigate 一次（绕过跨域读不到 contentDocument）。
//
// 线程模型（go-webview2 硬约束）：创建 WebView、Bind、Navigate、Run 必须在同一
// 线程，且消息循环 GetMessage 是线程相关的 —— 故整段流程锁在一个 OS 线程上；
// Terminate 线程安全，由定时 goroutine 在超时后调用以结束 Run。

import (
	"encoding/json"
	"runtime"
	"time"

	webview2 "github.com/jchv/go-webview2"
	"golang.org/x/sys/windows"
)

// showWindow 是 Win32 ShowWindow(hwnd, SW_HIDE) 的最小绑定。
// x/sys/windows 未导出 ShowWindow，这里用延迟加载的 user32.dll 调用。
func showWindow(hwnd windows.HWND, nCmdShow int32) {
	user32 := windows.NewLazySystemDLL("user32.dll")
	proc := user32.NewProc("ShowWindow")
	_, _, _ = proc.Call(uintptr(hwnd), uintptr(nCmdShow))
}

// browserScanScript 在每个新文档创建时注入（AddScriptToExecuteOnDocumentCreated）。
// 定时多次扫描：很多站点是异步/延迟把 src 写进 video，单次读取会漏。
const browserScanScript = `(function(){
  function send(){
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
    try { window.vidpeekReport(JSON.stringify(out)); } catch(e) {}
  }
  setTimeout(send, 300);
  setTimeout(send, 1200);
  setTimeout(send, 3000);
})();`

// browserSniff 返回 WebView2 兜底解析到的视频候选。
// 找不到 WebView2 Runtime 或加载失败时安全返回 nil，不影响上层。
func browserSniff(pageURL string, opts Options) []Entry {
	col := newBrowserCollector()

	// go-webview2 要求创建与 Run 在同一线程；锁 OS 线程，避免 goroutine 迁移。
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	w := webview2.NewWithOptions(webview2.WebViewOptions{
		Debug:     false,
		AutoFocus: false,
		WindowOptions: webview2.WindowOptions{
			Title:  "vidpeek-sniffer",
			Width:  1024,
			Height: 640,
		},
	})
	if w == nil {
		return nil // 未安装 WebView2 Runtime
	}
	defer w.Destroy()

	hideWindow(w)
	// WebView2/Chromium 在创建 controller、Resize、导航、 iframe 切换等时机
	// 会反复把宿主窗口 Show(SW_SHOW)，且 go-webview2 内部 New 时已 SetFocus。
	// 旧逻辑只压前 6 秒（60×100ms），慢站点解析超过 6 秒后黑框就冒出来——
	// 用户看到的「sniff 的 cmd 黑框」正是这个 vidpeek-sniffer 宿主窗口。
	// 改为持续压住整个 sniff 生命周期（直到 w.Run 返回），间隔 50ms 更快覆盖回显。
	stopHide := make(chan struct{})
	go func() {
		ticker := time.NewTicker(50 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-stopHide:
				return
			case <-ticker.C:
				hideWindow(w)
			}
		}
	}()
	defer close(stopHide)

	// RPC 回调：脚本把扫描结果投回 Go。
	_ = w.Bind("vidpeekReport", func(payload string) {
		var r browserScanResult
		if err := json.Unmarshal([]byte(payload), &r); err != nil {
			return
		}
		col.absorb(r, "browser-webview2")
	})
	w.Init(browserScanScript)

	// 超时后从后台线程 Terminate（线程安全），让 Run 退出。
	total := opts.Timeout
	if total <= 0 || total < browserWait*2 {
		total = browserWait*2 + 10*time.Second
	}
	timer := time.AfterFunc(total, func() { w.Terminate() })
	defer timer.Stop()

	// 阶段 1：加载主页面，等待脚本多轮扫描。
	w.Navigate(pageURL)

	// 阶段 2：把疑似播放器 iframe 当顶层页面再加载，读其中真正播放的 src。
	// 这里需要先让阶段 1 跑一会儿收集到 iframe，再用 Dispatch 切回 UI 线程导航。
	go func() {
		time.Sleep(browserWait)
		frames := col.playerFrames(pageURL)
		for _, frame := range frames {
			target := frame
			w.Dispatch(func() { w.Navigate(target) })
			time.Sleep(browserWait)
		}
		w.Terminate()
	}()

	w.Run() // 阻塞直到被上面的定时/阶段 goroutine Terminate
	return col.entries()
}

// hideWindow 把 WebView2 宿主窗口隐藏，后台渲染不打扰用户。
// WebView2 控制器本身也可 PutIsVisible(false)，但 go-webview2 接口未暴露；
// 直接对宿主 HWND 用 Win32 ShowWindow(SW_HIDE)。
func hideWindow(w webview2.WebView) {
	const swHide = 0
	hwnd := windows.HWND(uintptr(w.Window()))
	if hwnd != 0 {
		showWindow(hwnd, swHide)
	}
}
