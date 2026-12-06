//go:build !windows && !darwin && !linux
// +build !windows,!darwin,!linux

package sniffer

import "fmt"

// 其它平台：不支持自动读取 Chrome Cookie，安全降级（走环境变量/文件导入）。

func chromeLayouts() []chromeLayout { return nil }

func chromeMasterKey(layout chromeLayout) ([]byte, string, error) {
	return nil, "", fmt.Errorf("当前平台不支持自动读取 Chrome Cookie")
}

func decryptChromeBlob(encrypted, value []byte, key []byte) ([]byte, error) {
	return value, nil
}
