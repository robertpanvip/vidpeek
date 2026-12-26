//go:build windows

package main

import "syscall"

// detachConsole 让 GUI 模式主动脱离继承的控制台。
//
// exe 已用 -H=windowsgui 编译（PE Subsystem=3），资源管理器双击本不会弹 CMD 黑框；
// 但从已有控制台的父进程（cmd/PowerShell/预览面板/ShellExecute）启动时，子进程会
// 继承那个控制台，Rust 后端的 eprintln! 日志就显示在黑框里。这里在 GUI 分支主动
// FreeConsole 脱离，彻底消除黑框。offscreen 分支不调用（保留终端诊断输出）。
func detachConsole() {
	kernel32 := syscall.NewLazyDLL("kernel32.dll")
	free := kernel32.NewProc("FreeConsole")
	free.Call() // 无控制台时返回 0，安全忽略
}
