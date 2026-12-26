package main

// 回归：右侧栏滚动失效的两类根因。
//
// 1) 右栏曾写 height="100%"，本布局引擎会把 flex 子项按内容撑高，
//    box 高 == 内容高 → overflow:auto 的 max_scroll=0 → 剧集多时滚不动。
//    修复：改为固定像素高度（winH - header/padding），盒子不再被撑开。
//
// 2) 「可用视频」列表的 pick() 曾走 doCache() 全量下载：期间 dlState=running
//    让 Stage 显示「正在准备播放…」遮罩盖住画面，点片源后看起来播不了。
//    修复：pick() 改为 StartEpisodePlayback 立即起播。

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// gxSources 把所有 GX 真源拼起来搜索。main.gx 已拆成 state/actions/widgets/stage/app.gx，
// 这些源码级断言不应依赖某个符号落在哪个文件。
func gxSources(t *testing.T) string {
	t.Helper()
	files, err := filepath.Glob("*.gx")
	if err != nil || len(files) == 0 {
		t.Fatalf("未找到 GX 真源: %v", err)
	}
	var sb strings.Builder
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		sb.Write(b)
		sb.WriteByte('\n')
	}
	return sb.String()
}

// TestRightPanelFixedHeight 断言右栏用固定像素高度而非 100%。
func TestRightPanelFixedHeight(t *testing.T) {
	s := gxSources(t)
	// 不变量：任何 overflow:auto 滚动容器都不得用 height:100%（会被内容撑高、
	// 滚不动）；必须用固定像素或基于 winH 的计算高度。逐一检查所有滚动容器，
	// 而不是只看第一个——右栏之外还有剧集网格、历史列表等独立滚动区。
	for idx := 0; idx < len(s); {
		next := strings.Index(s[idx:], `overflow="auto"`)
		if next < 0 {
			break
		}
		at := idx + next
		start := strings.LastIndex(s[:at], "<div")
		if start < 0 {
			t.Fatal("overflow:auto 前找不到 <div 起始标签")
		}
		tag := s[start : at+len(`overflow="auto"`)]
		if strings.Contains(tag, `height="100%"`) {
			t.Fatalf("overflow:auto 容器 height=100%% 会被内容撑高导致滚不动，必须固定像素高度: %s", tag)
		}
		idx = at + 1
	}
	// 右栏本体仍须基于 winH 计算高度（适配窗口缩放）。
	if !strings.Contains(s, `height={fmt.sprint(winH - 90)}`) {
		t.Fatal("右栏固定高度应基于 winH 计算，以适配窗口缩放")
	}
}

// TestPickUsesImmediatePlayback 断言 pick() 改为即时起播，不再全量下载。
func TestPickUsesImmediatePlayback(t *testing.T) {
	s := gxSources(t)
	start := strings.Index(s, "func pick(")
	if start < 0 {
		t.Fatal("找不到 pick()")
	}
	rest := s[start:]
	if end := strings.Index(rest, "\nfunc "); end > 0 {
		rest = rest[:end]
	}
	if !strings.Contains(rest, "StartEpisodePlayback") {
		t.Fatal("pick() 应调用 StartEpisodePlayback 立即起播")
	}
	if strings.Contains(rest, "doCache()") {
		t.Fatal("pick() 不应调用 doCache() 全量下载——期间遮罩盖住画面，表现为播不了")
	}
	t.Log("pick() 即时起播，已确认")
}
