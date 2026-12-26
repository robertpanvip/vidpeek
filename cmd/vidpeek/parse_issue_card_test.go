package main

import (
	"strings"
	"testing"

	"github.com/robertpanvip/gox-core/runtime/scene"
)

// 解析失败/空结果的引导卡片迭代：
//   - classifyParseError 把 sniffer 原始错误归类成（标题, 建议），建议必须可操作；
//   - App 在 parseErr/parseHint 非空且不在解析中时渲染 ParseIssueCard
//     （错误=红色卡片含原因原文与重新解析按钮；空结果=橙色卡片含三条出路）。
func TestClassifyParseError(t *testing.T) {
	cases := []struct {
		name  string
		err   string
		title string
	}{
		{"超时", `sniffer: 抓取 "x" 失败: Get "x": context deadline exceeded (Client.Timeout exceeded while awaiting headers)`, "网络超时"},
		{"域名不存在", `sniffer: 抓取 "x" 失败: dial tcp: lookup bad.example.com: no such host`, "无法连接站点"},
		{"连接拒绝", `sniffer: 抓取 "x" 失败: dial tcp 127.0.0.1:8080: connect: connection refused`, "无法连接站点"},
		{"403 反爬", `sniffer: "x" 返回 HTTP 403`, "站点拒绝访问"},
		{"412 反爬", `sniffer: "x" 返回 HTTP 412`, "站点拒绝访问"},
		{"证书", `sniffer: 抓取 "x" 失败: x509: certificate has expired or is not yet valid`, "证书异常"},
		{"非法 URL", `sniffer: 非法 URL "ht!tp://x": invalid character "!"`, "地址无效"},
		{"未知兜底", `sniffer: 读取 "x" 失败: malformed page structure`, "解析失败"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			title, hint := classifyParseError(errorString(tc.err))
			if title != tc.title {
				t.Errorf("标题：want %q got %q", tc.title, title)
			}
			if hint == "" {
				t.Error("建议文案不得为空——必须告诉用户下一步做什么")
			}
			if !strings.Contains(hint, "直链") && !strings.Contains(hint, "Cookie") && !strings.Contains(hint, "重试") {
				t.Errorf("建议应包含可操作动作（直链/Cookie/重试），got: %s", hint)
			}
		})
	}
	_, hint := classifyParseError(nil)
	if _, h2 := classifyParseError(nil); h2 != "" || hint != "" {
		t.Error("nil 错误不得产生分类")
	}
}

// errorString 造一个 error 值（errors.New 的轻量替身，避免逐处 import errors）。
type errorString string

func (e errorString) Error() string { return string(e) }

func TestParseIssueCardInApp(t *testing.T) {
	reset := func() {
		parsing(false)
		parseErr("")
		parseMsg("")
		parseHint("")
		videoSrc("")
		parsing(false)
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

	t.Run("解析失败渲染错误卡片", func(t *testing.T) {
		reset()
		parseErr(`sniffer: "x" 返回 HTTP 403`)
		parseMsg("站点拒绝访问")
		parseHint("站点有反爬校验。点「同步 Cookie」后重试")
		inst := App(scene.Props{})
		for _, needle := range []string{"站点拒绝访问", "HTTP 403", "重新解析"} {
			if !findText(inst, needle) {
				t.Errorf("错误卡片应渲染 %q", needle)
			}
		}
	})

	t.Run("空结果渲染引导卡片", func(t *testing.T) {
		reset()
		parseMsg("未发现可下载的视频")
		parseHint(noResultHint)
		inst := App(scene.Props{})
		for _, needle := range []string{"未发现可下载的视频", "同步 Cookie", "重新解析"} {
			if !findText(inst, needle) {
				t.Errorf("引导卡片应渲染 %q", needle)
			}
		}
		if findText(inst, "HTTP 4") {
			t.Error("空结果卡片不得出现错误原文区")
		}
	})

	t.Run("成功解析不渲染卡片", func(t *testing.T) {
		reset()
		parseMsg("找到 3 个视频源")
		inst := App(scene.Props{})
		if findText(inst, "重新解析") {
			t.Error("解析成功时不应渲染引导卡片")
		}
	})

	t.Run("解析中不渲染卡片", func(t *testing.T) {
		reset()
		parsing(true)
		parseErr("旧错误残留")
		parseHint("旧建议残留")
		inst := App(scene.Props{})
		if findText(inst, "重新解析") {
			t.Error("解析进行中不应渲染引导卡片（避免与转圈同屏）")
		}
	})
}
