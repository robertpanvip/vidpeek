//go:build windows

package main

import (
	"syscall"
	"unsafe"
)

// measureInputRuneWidths 用 GDI 实测 Segoe UI 13px 下每个可打印 ASCII 的字符
// advance（px），返回逐 rune 宽度表供 widgets 精确计算光标前缀宽与窗口边界。
//
// 为什么不用固定的 narrow/wide 估算：比例字体下每个字符宽度差异极大
// （Segoe UI 13px 实测 '1'=7px、'i'=3px、'W'=12px、URL 平均 6.76px），
// 单一平均值必然在「留白」与「溢出」之间反复。GDI 逐 rune 累加与整串
// shaping 宽度完全一致（实测 diff=0），且与 Rust glyphon 同源（样本均值
// 6.21 vs 6.17，误差 <1%），用它做窗口预算彻底根治估算偏差。
//
// 字体句柄/DC 用完即释放；测量是一次性启动开销，不影响运行时帧率。
func measureInputRuneWidths() map[rune]float64 {
	gdi := syscall.NewLazyDLL("gdi32.dll")
	user32 := syscall.NewLazyDLL("user32.dll")

	createFont := gdi.NewProc("CreateFontW")
	getDC := user32.NewProc("GetDC")
	releaseDC := user32.NewProc("ReleaseDC")
	selectObject := gdi.NewProc("SelectObject")
	deleteObject := gdi.NewProc("DeleteObject")
	getExtent := gdi.NewProc("GetTextExtentPoint32W")

	// CreateFontW(13px, ...) → 负高度表示按像素；400=正常字重；face=Segoe UI。
	// 高度必须用 int32 变量转 uintptr（常量 -13 直接转 uintptr 会编译溢出）。
	face, _ := syscall.UTF16PtrFromString("Segoe UI")
	heightPx := int32(-13)
	hFont, _, _ := createFont.Call(
		uintptr(heightPx), // -13：按像素高的 Segoe UI 13px
		0, 0, 0,
		400, // FW_NORMAL
		0, 0, 0,
		1, // DEFAULT_CHARSET
		0, 0,
		5, // CLEARTYPE_QUALITY
		0,
		uintptr(unsafe.Pointer(face)),
	)
	if hFont == 0 {
		return nil
	}
	hdc, _, _ := getDC.Call(0)
	if hdc == 0 {
		deleteObject.Call(hFont)
		return nil
	}
	old, _, _ := selectObject.Call(hdc, hFont)

	out := make(map[rune]float64, 95)
	// 可打印 ASCII 32..126，覆盖 URL/普通文本全部字符。
	var buf [2]uint16
	var sz struct{ cx, cy int32 }
	for r := rune(32); r <= 126; r++ {
		buf[0] = uint16(r)
		buf[1] = 0
		ret, _, _ := getExtent.Call(hdc, uintptr(unsafe.Pointer(&buf[0])), 1, uintptr(unsafe.Pointer(&sz)))
		if ret != 0 && sz.cx > 0 {
			out[r] = float64(sz.cx)
		}
	}

	selectObject.Call(hdc, old)
	deleteObject.Call(hFont)
	releaseDC.Call(0, hdc)
	return out
}
