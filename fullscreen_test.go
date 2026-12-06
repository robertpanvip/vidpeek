package main

// 全屏与视频舞台比例的纯逻辑测试（不依赖真实窗口）。
// 覆盖：全屏状态切换；16:9 舞台内视频居中尺寸计算。

import "testing"

func TestFullscreenToggle(t *testing.T) {
	// 保存并恢复初值，避免污染其它测试。
	orig := fullscreenState
	defer func() { fullscreenState = orig }()

	fullscreenState = false
	if IsFullscreen() {
		t.Fatal("初始应为非全屏")
	}
	// 无窗口环境下 ApplyFullscreen 返回 error 属预期，但状态翻转逻辑仍可测。
	setFullscreenState(true)
	if !IsFullscreen() {
		t.Fatal("setFullscreenState(true) 后应为全屏")
	}
	setFullscreenState(false)
	if IsFullscreen() {
		t.Fatal("setFullscreenState(false) 后应为非全屏")
	}
	if got := toggleFullscreenState(); !got {
		t.Fatal("从非全屏 toggle 后应为全屏")
	}
	if got := toggleFullscreenState(); got {
		t.Fatal("再次 toggle 后应回到非全屏")
	}
}

func TestStageVideoRect16x9(t *testing.T) {
	cases := []struct {
		name       string
		stageW     float64
		stageH     float64
		wantW      float64
		wantH      float64
	}{
		{"宽屏舞台按高定宽", 1000, 400, 711.11, 400},
		{"高舞台按宽定高", 400, 1000, 400, 225},
		{"恰好16:9", 960, 540, 960, 540},
		{"窗口1180舞台", 780, 470, 780, 438.75},
	}
	const ar = 16.0 / 9.0
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			w, h := StageVideoRect(c.stageW, c.stageH)
			if abs(w-c.wantW) > 0.5 || abs(h-c.wantH) > 0.5 {
				t.Fatalf("StageVideoRect(%v,%v)=(%.2f,%.2f), want (%.2f,%.2f)",
					c.stageW, c.stageH, w, h, c.wantW, c.wantH)
			}
			if abs(w/h-ar) > 0.01 {
				t.Fatalf("结果非 16:9: %.2f/%.2f=%.4f", w, h, w/h)
			}
			if w > c.stageW+0.5 || h > c.stageH+0.5 {
				t.Fatalf("结果超出舞台: %.2fx%.2f > %.2fx%.2f", w, h, c.stageW, c.stageH)
			}
		})
	}
}

// 布局常量：窗口尺寸 → 画面区可用尺寸的差值（来自 main.gx 的固定 chrome）。
// 顶部工具栏 58 + 主体 padding 32 + 底部说明行 20 + gap 12 = 122。
// 信息条/控制条已改为 position:absolute 浮层，浮在视频之上、不占舞台文档流高度，
// 故不再扣除原 74+78=152px——视频铺满整个 Stage 是浮层叠层的应有之义。
// 本测试期望值由这组 chrome 常量经 StageVideoRect(16:9 contain) 推导，非魔法数字。
const (
	testChromeH = 122.0
	testChromeW = 408.0 // 主体 padding 32 + gap 16 + 右栏 360
)

func TestStageVideoSize(t *testing.T) {
	cases := []struct {
		winW, winH int
		wantW      int
		wantH      int
	}{
		{1180, 780, 772, 434},   // 默认窗口
		{1920, 1080, 1512, 851}, // 全屏（舞台更高，视频按宽定高铺满）
		{1366, 768, 958, 539},   // 常见笔记本
	}
	for _, c := range cases {
		w, h := StageVideoSize(c.winW, c.winH)
		if abs(float64(w-c.wantW)) > 1 || abs(float64(h-c.wantH)) > 1 {
			t.Fatalf("StageVideoSize(%d,%d)=(%d,%d), want (%d,%d)",
				c.winW, c.winH, w, h, c.wantW, c.wantH)
		}
		if abs(float64(w)/float64(h)-16.0/9.0) > 0.02 {
			t.Fatalf("非 16:9: %dx%d", w, h)
		}
		if w > c.winW-int(testChromeW) || h > c.winH-int(testChromeH) {
			t.Fatalf("溢出画面区: %dx%d", w, h)
		}
	}
}

func abs(x float64) float64 {
	if x < 0 {
		return -x
	}
	return x
}

// TestFullscreenIconsAreMainstream 验证全屏图标是主流的「四角对角箭头」，
// 而非旧的上下双箭头（expand-all/collapse-all）。四角箭头各占一个象限：
// 进入全屏四角向外，退出全屏四角向内。
func TestFullscreenIconsAreMainstream(t *testing.T) {
	for name, svg := range map[string]string{
		"enter": svgFullscreenEnter,
		"exit":  svgFullscreenExit,
	} {
		if svg == "" {
			t.Fatalf("%s 图标 SVG 为空", name)
		}
		// 四角箭头应有 4 条 path（左上/右上/左下/右下）。
		paths := countOccurrences(svg, "<path")
		if paths < 4 {
			t.Fatalf("%s 图标只有 %d 条 path，主流四角箭头应为 4 条: %s", name, paths, svg)
		}
		if !contains(svg, "currentColor") {
			t.Fatalf("%s 图标未用 currentColor，无法注入主题色", name)
		}
	}
	// 不能是旧的上下双箭头图标。
	if contains(svgFullscreenEnter, "expand-all") || countOccurrences(svgFullscreenEnter, "<path") < 4 {
		t.Fatal("进入全屏图标仍是旧的上下双箭头")
	}
}

func countOccurrences(s, sub string) int {
	n := 0
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			n++
		}
	}
	return n
}

func contains(s, sub string) bool {
	return len(sub) > 0 && countOccurrences(s, sub) > 0
}

// TestVideoOverlayText 验证画面浮层标题/副标题的格式化：
// 标题优先剧集标题，其次片源标签；副标题显示第几集/共几集与格式。
func TestVideoOverlayText(t *testing.T) {
	cases := []struct {
		epTitle, label string
		wantTitle      string
	}{
		{"第3集", "某片源", "第3集"},
		{"", "某片源", "某片源"},
		{"第7话", "", "第7话"},
		{"", "", ""},
	}
	for _, c := range cases {
		if got := VideoOverlayTitle(c.epTitle, c.label); got != c.wantTitle {
			t.Fatalf("VideoOverlayTitle(%q,%q)=%q, want %q", c.epTitle, c.label, got, c.wantTitle)
		}
	}

	subs := []struct {
		cur, total int
		fmt        string
		want       string
	}{
		{2, 10, "MP4", "第 3 / 10 集 · MP4"},
		{0, 8, "M3U8", "第 1 / 8 集 · M3U8"},
		{0, 0, "MP4", "MP4"},
		{0, 1, "", "第 1 / 1 集"},
	}
	for _, c := range subs {
		if got := VideoOverlaySubtitle(c.cur, c.total, c.fmt); got != c.want {
			t.Fatalf("VideoOverlaySubtitle(%d,%d,%q)=%q, want %q", c.cur, c.total, c.fmt, got, c.want)
		}
	}
}
