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
// 顶部工具栏 58 + 主体 padding 32 + 底部说明行 20 + gap 12 + 舞台顶部信息条 74 + 控制条 78 = 274
const (
	testChromeH = 274.0
	testChromeW = 408.0 // 主体 padding 32 + gap 16 + 右栏 360
)

func TestStageVideoSize(t *testing.T) {
	cases := []struct {
		winW, winH int
		wantW      int
		wantH      int
	}{
		{1180, 780, 772, 434},   // 默认窗口
		{1920, 1080, 1432, 806}, // 全屏（按高定宽）
		{1366, 768, 878, 494},   // 常见笔记本（受画面区高度限制，按高定宽）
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
