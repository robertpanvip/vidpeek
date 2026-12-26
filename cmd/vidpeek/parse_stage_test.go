package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/robertpanvip/gox-core/runtime/scene"
	"github.com/robertpanvip/vidpeek/sniffer"
)

// 解析分段进度 + Cookie 引导迭代：
//   - sniffer.Options.OnStage 在解析链各阶段回调（识别链接→抓取页面→分析页面），
//     浏览器兜底单独亮「浏览器渲染」；
//   - ParseStageSub 把阶段+耗时拼成 LoadingOrb 副标题；
//   - classifyCookieIssue 把 Cookie 同步失败/0 个 Cookie 归为可操作引导；
//   - App 在 cookieHint 非空时渲染橙色提示块，正常时不渲染。

func TestParseStageCallback(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte(`<html><body><p>没有视频的普通页面</p></body></html>`))
	}))
	defer srv.Close()

	var stages []string
	res, err := sniffer.FetchWithTrace(srv.URL+"/p/1.html", sniffer.Options{
		Timeout: 5 * time.Second,
		OnStage: func(stage string) { stages = append(stages, stage) },
	})
	if err != nil {
		t.Fatalf("解析不应报错（页面正常只是无视频）: %v", err)
	}
	if len(res.Entries) != 0 {
		t.Fatalf("无视频页面不应命中: %+v", res.Entries)
	}
	// 至少依次经历：识别链接 → 抓取页面 → 分析页面（浏览器兜底在非 Windows 降级，不回调）。
	wantPrefix := []string{"识别链接", "抓取页面", "分析页面"}
	if len(stages) < len(wantPrefix) {
		t.Fatalf("阶段回调过少: %v", stages)
	}
	for i, w := range wantPrefix {
		if stages[i] != w {
			t.Errorf("阶段[%d]: want %q got %q（全部=%v）", i, w, stages[i], stages)
		}
	}
}

func TestParseStageSub(t *testing.T) {
	if got := ParseStageSub("", "0"); got != "正在解析片源" {
		t.Errorf("无阶段回投时退回通用文案: %q", got)
	}
	if got := ParseStageSub("抓取页面", "7"); got != "抓取页面 · 7s" {
		t.Errorf("阶段+耗时副标题: %q", got)
	}
}

func TestClassifyCookieIssue(t *testing.T) {
	cases := []struct {
		name   string
		err    error
		res    sniffer.ChromeCookieResult
		needle string // 引导文案必须包含的关键词
	}{
		{"Chrome 运行中锁库", errorString(`读取 Cookies 失败: database is locked`), sniffer.ChromeCookieResult{}, "锁定"},
		{"域名提取失败", errorString(`无法从地址提取域名：x`), sniffer.ChromeCookieResult{}, "直链"},
		{"App-Bound 加密", nil, sniffer.ChromeCookieResult{Warnings: []string{"检测到 Chrome 127+ App-Bound 加密(v20)，已跳过"}}, "登录"},
		{"站点未登录", nil, sniffer.ChromeCookieResult{Warnings: []string{"本机 Chrome 中没有该站点的可用 Cookie（或全部无法解密）"}}, "登录"},
		{"无浏览器数据目录", nil, sniffer.ChromeCookieResult{Warnings: []string{"未在本机找到 Chrome/Edge/Chromium 用户数据目录"}}, "直链"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			hint := classifyCookieIssue(tc.err, tc.res)
			if hint == "" {
				t.Fatal("异常情形必须给出引导")
			}
			if !strings.Contains(hint, tc.needle) {
				t.Errorf("引导应包含 %q，got: %s", tc.needle, hint)
			}
			if !strings.Contains(hint, "直链") && !strings.Contains(hint, "登录") && !strings.Contains(hint, "重试") {
				t.Errorf("引导必须可操作（直链/登录/重试），got: %s", hint)
			}
		})
	}
	// 一切正常：同步到 Cookie 不引导；0 个且无警告给通用退路。
	if h := classifyCookieIssue(nil, sniffer.ChromeCookieResult{Count: 5}); h != "" {
		t.Errorf("同步成功不应引导: %q", h)
	}
	if h := classifyCookieIssue(nil, sniffer.ChromeCookieResult{}); h == "" {
		t.Error("0 个 Cookie 且无警告也应给通用退路")
	}
}

func TestCookieHintInApp(t *testing.T) {
	reset := func() {
		parsing(false)
		parseErr("")
		parseMsg("")
		parseHint("")
		videoSrc("")
		cookieMsg("")
		cookieCount(0)
		cookieHint("")
	}
	defer reset()

	findText := func(inst *scene.Instance, needle string) bool {
		var found bool
		var walk func(*scene.Node)
		walk = func(n *scene.Node) {
			if strings.Contains(n.Text, needle) {
				found = true
			}
			for _, c := range n.Children {
				walk(c)
			}
		}
		walk(inst.Root())
		return found
	}

	t.Run("Cookie 问题渲染橙色引导块", func(t *testing.T) {
		reset()
		cookieMsg("Chrome Cookie：检测到 Chrome 127+ App-Bound 加密(v20)，已跳过")
		cookieHint("新版本 Chrome 的加密无法本地解密。在系统浏览器登录站点后用普通解析即可，或直接粘贴视频直链")
		inst := App(scene.Props{})
		for _, needle := range []string{"Cookie 提示", "App-Bound", "直链"} {
			if !findText(inst, needle) {
				t.Errorf("Cookie 引导块应渲染 %q", needle)
			}
		}
	})

	t.Run("Cookie 正常不渲染引导块", func(t *testing.T) {
		reset()
		cookieMsg("已从 Chrome 同步 5 个 Cookie（example.com）")
		cookieCount(5)
		inst := App(scene.Props{})
		if findText(inst, "Cookie 提示") {
			t.Error("Cookie 正常时不应渲染引导块")
		}
	})
}
