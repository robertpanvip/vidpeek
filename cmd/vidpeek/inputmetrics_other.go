//go:build !windows

package main

// measureInputRuneWidths 非 Windows 平台返回 nil：widgets 回退到 narrow/wide
// 估算（桌面交付目标为 Windows，其它平台仅保证可编译）。
func measureInputRuneWidths() map[rune]float64 { return nil }
