//go:build darwin
// +build darwin

package sniffer

// macOS 平台的 Chrome Cookie 密钥获取与解密。
//
// 主密钥派生：security 命令读 Keychain 中 "Chrome Safe Storage" 密码，
// 经 PBKDF2-HMAC-SHA1(salt="saltysalt", iterations=1003, keyLen=16) 得到 AES-128 key。
// Cookie blob 为 v10/v11 + AES-128-CBC，IV 为 16 个空格，PKCS#7 去填充。
// Chrome 127+ 的 v20/ABE 同样降级。
//
// 用 os/exec 调系统 security 命令而不是 cgo Keychain API：无需 CGO、无额外依赖，
// security 是 macOS 自带工具，读的是当前登录用户的 login keychain。

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// chromeLayouts 列出 macOS 上 Chrome / Edge / Chromium 的数据目录。
// GX_CHROME_USER_DATA 可覆盖为用户自定义的 User Data 根目录（便于非标准安装/测试）。
func chromeLayouts() []chromeLayout {
	if override := os.Getenv("GX_CHROME_USER_DATA"); override != "" {
		return []chromeLayout{{Browser: "Chrome", UserData: override, DBRel: "Cookies"}}
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return nil
	}
	base := filepath.Join(home, "Library", "Application Support")
	rel := []struct {
		browser string
		dir     string
	}{
		{"Chrome", filepath.Join("Google", "Chrome")},
		{"Edge", filepath.Join("Microsoft", "Edge")},
		{"Chromium", "Chromium"},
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

// chromeMasterKey 从 Keychain 取 "Chrome Safe Storage" 密码并派生 AES-128 密钥。
func chromeMasterKey(layout chromeLayout) ([]byte, string, error) {
	password, err := keychainPassword(layout.Browser)
	if err != nil || password == "" {
		// 回退到固定口令（部分 Chromium 构建未写 Keychain）。
		password = "peanuts"
	}
	key := pbkdf2Key([]byte(password), []byte("saltysalt"), 1003, 16)
	return key, "Keychain/PBKDF2", nil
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

// keychainPassword 用 security 命令读 Keychain 条目。
func keychainPassword(browser string) (string, error) {
	service := "Chrome Safe Storage"
	if browser == "Edge" {
		service = "Microsoft Edge Safe Storage"
	}
	cmd := exec.Command("security", "find-generic-password", "-w", "-a", service, "-s", service)
	out, err := cmd.Output()
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}
