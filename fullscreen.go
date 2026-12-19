package main

// fullscreen.go —— 全屏控制与视频舞台比例桥。
//
// GX（main.gx）通过大写 selector 调用：IsFullscreen / ToggleFullscreen /
// StageVideoRect。真正的窗口全屏委托给 gox-core 的 platform.WindowCtl，
// 其在 gox-backend 初始化时注入了 winit Borderless 全屏实现。
// 没有注入后端（如纯 go test）时 SetFullscreen 返回 ErrUnsupported，
// 这里安全降级：状态本机翻转，UI 仍可用，不 panic。

import (
	"github.com/robertpanvip/gox-core/platform"
)

// 主流全屏图标：四角对角箭头（Material/Lucide maximize/minimize 风格），
// 四个象限各一条 path。进入时箭头向外，退出时箭头向内。
// 用 currentColor，由 widgets.Icon 注入主题色。
const (
	svgFullscreenEnter = `<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"><path d="M8 8 L3 3 M3 8 V3 H8"/><path d="M16 8 L21 3 M21 8 V3 H16"/><path d="M16 16 L21 21 M21 16 V21 H16"/><path d="M8 16 L3 21 M3 16 V21 H8"/></svg>`
	svgFullscreenExit  = `<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"><path d="M3 3 L8 8 M8 3 V8 H3"/><path d="M21 3 L16 8 M16 3 V8 H21"/><path d="M21 21 L16 16 M16 21 V16 H21"/><path d="M3 21 L8 16 M8 21 V16 H3"/></svg>`

	// AI 超分图标：魔法闪光（Sparkles，Lucide 风格），象征 AI 画质增强。
	svgAISparkles = `<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"><path d="M12 3l1.6 4.4L18 9l-4.4 1.6L12 15l-1.6-4.4L6 9l4.4-1.6L12 3z"/><path d="M19 14l.8 2.2L22 17l-2.2.8L19 20l-.8-2.2L16 17l2.2-.8L19 14z"/><path d="M5 2l.6 1.6L7 4l-1.4.4L5 6l-.6-1.6L3 4l1.4-.4L5 2z"/></svg>`
)

// fullscreenState 是 GX 侧唯一可信的全屏状态源（UI 图标据此切换）。
// 真实窗口可能由用户按 F11/ESC 触发系统级全屏，届时由事件回调同步此值。
var fullscreenState = false

// IsFullscreen 返回当前是否处于全屏。
func IsFullscreen() bool { return fullscreenState }

// setFullscreenState 仅翻转本机状态（供无窗口测试与事件回调用）。
func setFullscreenState(on bool) { fullscreenState = on }

// toggleFullscreenState 翻转并返回新状态。
func toggleFullscreenState() bool {
	fullscreenState = !fullscreenState
	return fullscreenState
}

// ApplyFullscreen 请求后端把窗口切到/退出全屏，并同步状态。
// 后端未就绪时忽略错误（状态仍翻转），保证 UI 不卡死。
func ApplyFullscreen(on bool) {
	_ = platform.WindowCtl.SetFullscreen(on)
	fullscreenState = on
}

// ToggleFullscreen 切换全屏并返回新状态。GX 的 onClick 可直接绑定。
func ToggleFullscreen() bool {
	on := toggleFullscreenState()
	_ = platform.WindowCtl.SetFullscreen(on)
	return on
}

// StageVideoRect 给定舞台可用宽高，返回 16:9 contain 后的视频显示尺寸。
// 用于让 <video> 在任意窗口/全屏尺寸下都保持主流比例、居中且不溢出。
func StageVideoRect(stageW, stageH float64) (float64, float64) {
	if stageW <= 0 || stageH <= 0 {
		return 0, 0
	}
	const ar = 16.0 / 9.0
	w := stageW
	h := w / ar
	if h > stageH {
		h = stageH
		w = h * ar
	}
	return w, h
}

// main.gx 的固定 chrome 尺寸：窗口尺寸扣除这些得到舞台画面区可用尺寸。
// 横向：主体 padding 16*2 + gap 16 + 右栏 360 = 408
// 纵向：工具栏 58 + 主体 padding 16*2 + 底部说明行约 20 + gap 12 = 122。
//       信息条与控制条改为 position:absolute 浮层后不再占舞台文档流高度，
//       舞台画面区铺满整个 Stage，故不再扣除原 74+78=152px（否则视频偏小留黑边）。
const (
	stageChromeW = 408
	stageChromeH = 122
)

// StageVideoSize 由窗口逻辑尺寸算出 <video> 应使用的 16:9 像素尺寸，
// 使其在任何窗口/全屏尺寸下都居中铺满舞台且不溢出。bridge 轮询窗口尺寸后回投 GX。
// 全屏时工具栏/右栏/状态行全部隐藏、body padding 归零，chrome 同步归零——
// 否则视频仍按窗口态扣 408px 宽，全屏画面右侧留黑边（用户看到的"全屏不满屏"）。
func StageVideoSize(winW, winH int) (int, int) {
	if winW <= 0 || winH <= 0 {
		return 0, 0
	}
	cw, ch := stageChromeW, stageChromeH
	if fullscreenState {
		cw, ch = 0, 0
	}
	stageW := float64(winW - cw)
	stageH := float64(winH - ch)
	w, h := StageVideoRect(stageW, stageH)
	return int(w + 0.5), int(h + 0.5)
}
