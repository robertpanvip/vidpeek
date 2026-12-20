//go:build !windows

package main

// detachConsole 在非 Windows 平台为空操作。
func detachConsole() {}
