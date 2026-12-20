//go:build windows

package main

import "syscall"

// noWindowAttr 让 exec 启动的子进程（python/ffmpeg/ffprobe）不弹 CMD 黑框。
// 主 exe 已是 GUI 子系统，但从终端/预览面板启动时子进程会继承控制台，
// 每次 AI 超分 / HLS 合并都会闪出黑框。CREATE_NO_WINDOW = 0x08000000。
func noWindowAttr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{CreationFlags: 0x08000000}
}
