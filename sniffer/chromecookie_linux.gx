//go:build linux
// +build linux

package sniffer

// Linux 平台的 Chrome Cookie 密钥获取与解密。
//
// 主密钥派生：Chrome 在 Linux 上用口令 "peanuts" + salt "saltysalt"，
// PBKDF2-HMAC-SHA1 迭代 1 次得到 16 字节 AES-128 key（若 keyring 不可用时的固定回退）。
// Cookie blob 为 v10/v11 + AES-128-CBC，IV 为 16 个空格。
// Chrome 127+ 的 v20/ABE 同样降级。

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// chromeLayouts 列出 Linux 上 Chrome / Edge / Chromium 的数据目录。
// GX_CHROME_USER_DATA 可覆盖为用户自定义的 User Data 根目录（便于非标准安装/测试）。
func chromeLayouts() []chromeLayout {
	if override := os.Getenv("GX_CHROME_USER_DATA"); override != "" {
		return []chromeLayout{{Browser: "Chrome", UserData: override, DBRel: "Cookies"}}
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return nil
	}
	base := filepath.Join(home, ".config")
	rel := []struct {
		browser string
		dir     string
	}{
		{"Chrome", "google-chrome"},
		{"Edge", "microsoft-edge"},
		{"Chromium", "chromium"},
	}
	var out []chromeLayout
	for _, r := range rel {
		ud := filepath.Join(base, r.dir)
		if _, err := os.Stat(ud); err == nil {
			out = append(out, chromeLayout{Browser: r.browser, UserData: ud, DBRel: "Cookies"})
		}
	}
	return out
}

// chromeMasterKey 派生 Linux 固定口令密钥。
func chromeMasterKey(layout chromeLayout) ([]byte, string, error) {
	key := pbkdf2Key([]byte("peanuts"), []byte("saltysalt"), 1, 16)
	return key, "peanuts/PBKDF2", nil
}

// decryptChromeBlob 按前缀选择解密方式。
func decryptChromeBlob(encrypted, value []byte, key []byte) ([]byte, error) {
	if len(encrypted) == 0 {
		return value, nil
	}
	prefix := string(encrypted)
	if len(encrypted) >= 4 {
		prefix = string(encrypted[:4])
	}
	if strings.HasPrefix(prefix, "v20") || strings.HasPrefix(prefix, "APPB") {
		return nil, fmt.Errorf("app-bound encryption (v20/APPB)")
	}
	if strings.HasPrefix(prefix, "v10") || strings.HasPrefix(prefix, "v11") {
		if len(key) == 0 {
			return nil, fmt.Errorf("缺少 AES 密钥，无法解密 v10/v11 Cookie")
		}
		return DecryptCBCValue(encrypted, key)
	}
	return value, nil
}
