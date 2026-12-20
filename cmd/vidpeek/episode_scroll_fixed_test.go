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
	// 定位右栏声明（片源栏，带 overflow="auto"）。
	idx := strings.Index(s, `overflow="auto"`)
	if idx < 0 {
		t.Fatal("右栏缺少 overflow=auto")
	}
	// 取该 div 的起始标签片段（往前找最近的 '<div'）。
	start := strings.LastIndex(s[:idx], "<div")
	tag := s[start : idx+len(`overflow="auto"`)]
	if strings.Contains(tag, `height="100%"`) {
		t.Fatal("右栏 height=100% 会被内容撑高，导致 overflow:auto 滚不动；必须用固定像素高度")
	}
	if !strings.Contains(tag, "winH") {
		t.Fatal("右栏固定高度应基于 winH 计算，以适配窗口缩放")
	}
	t.Logf("右栏高度声明: %s", strings.TrimSpace(tag))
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
