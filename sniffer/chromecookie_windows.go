//go:build windows
// +build windows

package sniffer

// Windows 平台的 Chrome Cookie 密钥获取与解密。
//
// 主路径（Chrome < 127 / 关闭 ABE）：
//   Local State → os_crypt.encrypted_key（base64，"DPAPI" 前缀）→ CryptUnprotectData
//   得到 32 字节主密钥 → AES-256-GCM 解密 v10 blob。
//
// 降级（Chrome 127+ App-Bound Encryption / v20 / APPB）：
//   主密钥被 ABE 锁在浏览器进程的 IElevator COM 服务里，普通进程无法解。
//   这里不注入浏览器进程（避免安全风险），而是返回明确的降级提示，
//   引导用户用「从文件导入 Cookie」或关闭 ABE 后重试。

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

// chromeLayouts 列出 Windows 上 Chrome / Edge / Chromium 的数据目录。
// GX_CHROME_USER_DATA 可覆盖为用户自定义的 User Data 根目录（便于非标准安装/测试）。
func chromeLayouts() []chromeLayout {
	if override := os.Getenv("GX_CHROME_USER_DATA"); override != "" {
		return []chromeLayout{{Browser: "Chrome", UserData: override, DBRel: filepath.Join("Network", "Cookies")}}
	}
	local := os.Getenv("LOCALAPPDATA")
	if local == "" {
		home, _ := os.UserHomeDir()
		local = filepath.Join(home, "AppData", "Local")
	}
	rel := []struct {
		browser string
		base    string
	}{
		{"Chrome", filepath.Join("Google", "Chrome", "User Data")},
		{"Edge", filepath.Join("Microsoft", "Edge", "User Data")},
		{"Chromium", filepath.Join("Chromium", "User Data")},
	}
	var out []chromeLayout
	for _, r := range rel {
		ud := filepath.Join(local, r.base)
		if _, err := os.Stat(ud); err == nil {
			out = append(out, chromeLayout{Browser: r.browser, UserData: ud, DBRel: filepath.Join("Network", "Cookies")})
		}
	}
	return out
}

// chromeMasterKey 用 DPAPI 解出 AES-256 主密钥。
func chromeMasterKey(layout chromeLayout) ([]byte, string, error) {
	raw := readLocalStateKeyRaw(layout.UserData)
	if raw == "" {
		// 尝试 app_bound_encrypted_key，给出精准降级提示。
		ls, _ := os.ReadFile(filepath.Join(layout.UserData, "Local State"))
		if strings.Contains(string(ls), "app_bound_encrypted_key") {
			return nil, "", fmt.Errorf("app-bound encryption: 该 Chrome 使用 v20/ABE 主密钥")
		}
		return nil, "", fmt.Errorf("Local State 未找到 os_crypt.encrypted_key")
	}
	blob, err := decodeLocalStateKey(raw)
	if err != nil {
		return nil, "", err
	}
	plain, err := cryptUnprotect(blob)
	if err != nil {
		return nil, "", fmt.Errorf("DPAPI 解密失败：%w", err)
	}
	if len(plain) != 32 {
		return nil, "", fmt.Errorf("主密钥长度异常：%d（期望 32）", len(plain))
	}
	return plain, "DPAPI/v10", nil
}

// decryptChromeBlob 按 blob 前缀选择解密方式。
func decryptChromeBlob(encrypted, value []byte, key []byte) ([]byte, error) {
	if len(encrypted) == 0 {
		return value, nil // 明文 Cookie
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
			return nil, fmt.Errorf("缺少 AES 主密钥，无法解密 v10 Cookie")
		}
		return DecryptGCMValue(encrypted, key)
	}
	// 老式 DPAPI blob（0x01 0x00 0x00 0x00 ...）
	if len(encrypted) > 20 && encrypted[0] == 0x01 {
		return cryptUnprotect(encrypted)
	}
	// 兜底当作明文
	return value, nil
}

// cryptUnprotect 调用 Windows DPAPI CryptUnprotectData（当前用户上下文）。
func cryptUnprotect(data []byte) ([]byte, error) {
	if len(data) == 0 {
		return nil, fmt.Errorf("空 DPAPI 数据")
	}
	crypt32 := windows.NewLazySystemDLL("crypt32.dll")
	proc := procCache(crypt32, "CryptUnprotectData")
	if proc == nil {
		return nil, fmt.Errorf("加载 CryptUnprotectData 失败")
	}

	type dataBlob struct {
		cbData uint32
		pbData *byte
	}
	in := dataBlob{cbData: uint32(len(data)), pbData: &data[0]}
	var out dataBlob

	r, _, callErr := proc.Call(
		uintptr(unsafe.Pointer(&in)),
		0, // ppszDataDescr
		0, // pOptionalEntropy
		0, // pvReserved
		0, // pPromptStruct
		0, // dwFlags
		uintptr(unsafe.Pointer(&out)),
	)
	if r == 0 {
		if callErr != nil && callErr.Error() != "The operation completed successfully." {
			return nil, callErr
		}
		return nil, fmt.Errorf("CryptUnprotectData 返回失败")
	}
	if out.cbData == 0 || out.pbData == nil {
		return nil, fmt.Errorf("CryptUnprotectData 返回空数据")
	}
	defer localFree(uintptr(unsafe.Pointer(out.pbData)))
	plain := make([]byte, out.cbData)
	copy(plain, unsafe.Slice(out.pbData, int(out.cbData)))
	return plain, nil
}

// procCache 简单缓存已解析的 proc，避免每次 GetProcAddress。
func procCache(dll *windows.LazyDLL, name string) *windows.LazyProc {
	return dll.NewProc(name)
}

// localFree 释放 DPAPI 返回的内存（kernel32.LocalFree）。
func localFree(h uintptr) {
	kernel32 := windows.NewLazySystemDLL("kernel32.dll")
	kernel32.NewProc("LocalFree").Call(h)
}
