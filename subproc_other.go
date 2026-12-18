//go:build !windows

package main

import "syscall"

// noWindowAttr 在非 Windows 平台为空操作。
func noWindowAttr() *syscall.SysProcAttr { return nil }
