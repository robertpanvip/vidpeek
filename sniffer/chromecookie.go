package sniffer

// chromecookie.go —— 从本机 Chrome/Chromium/Edge 自动同步站点 Cookie（平台无关层）。
//
// 设计目标：用户在浏览器里登录过目标站点后，VidPeek 解析该站点时自动带上对应 Cookie，
// 免得手工导出 Netscape 文件或复制 GX_COOKIE。全链路只读本机 Cookie 数据库，不联网、
// 不上传、不落盘明文。
//
// 分层：
//   - 本文件：读取 SQLite、按域名过滤、合并去重、拼 Cookie 头并注入全局 Header；
//     同时提供 AES-GCM / AES-CBC 两个纯算法函数，便于在任意平台单测。
//   - chromecookie_windows.go：DPAPI 解 Local State → AES-256-GCM（v10）；v20/ABE 降级。
//   - chromecookie_darwin.go：Keychain "Chrome Safe Storage" → PBKDF2 → AES-128-CBC。
//   - chromecookie_linux.go：keyring/"peanuts" → PBKDF2 → AES-128-CBC。
//   - chromecookie_other.go：不支持平台的降级。
//
// Chrome Cookie 加密速查（encrypted_value 前缀）：
//   - 空 / 无前缀        → 明文，直接取 value
//   - "v10"              → Windows: AES-256-GCM(key=DPAPI(Local State)); Unix: AES-128-CBC
//   - "v11"              → Unix: AES-128-CBC（同 v10，PBKDF2 迭代次数依平台）
//   - "v20" / "APPB"     → Chrome 127+ App-Bound Encryption，需浏览器进程 COM，降级
//   - 0x01 开头          → 老 DPAPI blob（Windows < 80），仅 Windows 可解

import (
	"crypto/aes"
	"crypto/cipher"
	"database/sql"
	"encoding/base64"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"golang.org/x/crypto/pbkdf2"
	"crypto/sha1"
	_ "modernc.org/sqlite"
)

// pbkdf2Key 用 PBKDF2-HMAC-SHA1 派生对称密钥，供 macOS/Linux 平台文件使用。
func pbkdf2Key(password, salt []byte, iter, keyLen int) []byte {
	return pbkdf2.Key(password, salt, iter, keyLen, sha1.New)
}

// ChromeCookieResult 是一次同步的结果快照，回投给 UI 展示。
type ChromeCookieResult struct {
	Domain   string   // 目标站点 host
	Count    int      // 命中并注入的 Cookie 数
	Header   string   // 实际注入的 Cookie 头（可能很长，UI 只展示 Count）
	Source   string   // 命中的 profile / 密钥来源描述
	Skipped  int      // 因加密无法解密而跳过的 Cookie 数
	Warnings []string // 降级提示（如 v20 App-Bound Encryption）
}

// chromeLayout 描述一个浏览器安装的 Cookie 库位置。
type chromeLayout struct {
	Browser   string // Chrome / Edge / Chromium，仅用于展示
	UserData  string // User Data 根目录（Local State 所在处）
	DBRel     string // Cookie 库相对 profile 目录的路径，如 "Cookies" 或 "Network/Cookies"
}

// chromeCookieRow 是从 cookies 表读出的原始行。
type chromeCookieRow struct {
	Host      string
	Name      string
	Value     string
	Encrypted []byte
}

// SyncChromeCookies 从页面 URL 提取 host，同步本机 Chrome 中该域名的 Cookie 到全局 Header。
// 找不到浏览器 / 无匹配 Cookie 时返回带说明的结果而非硬错误，便于 UI 给出友好提示。
func SyncChromeCookies(rawURL string) (ChromeCookieResult, error) {
	host := extractHost(rawURL)
	if host == "" {
		return ChromeCookieResult{}, fmt.Errorf("无法从地址提取域名：%s", rawURL)
	}
	res := ChromeCookieResult{Domain: host}

	layouts := chromeLayouts()
	if len(layouts) == 0 {
		res.Warnings = append(res.Warnings, "未在本机找到 Chrome/Edge/Chromium 用户数据目录")
		return res, nil
	}

	// 每个安装的 master key 只取一次，复用给该安装下的所有 profile。
	type keyInfo struct {
		key    []byte
		source string
		err    error
	}
	keyCache := map[string]keyInfo{}

	merged := map[string]string{}
	for _, layout := range layouts {
		ki, ok := keyCache[layout.UserData]
		if !ok {
			ki = keyInfo{}
			ki.key, ki.source, ki.err = chromeMasterKey(layout)
			keyCache[layout.UserData] = ki
		}

		profiles := chromeProfiles(layout)
		for _, profile := range profiles {
			dbPath := filepath.Join(profile, layout.DBRel)
			if _, err := os.Stat(dbPath); err != nil {
				continue
			}
			rows, err := readChromeCookieRows(dbPath, host)
			if err != nil {
				res.Warnings = append(res.Warnings, fmt.Sprintf("读取 %s 失败：%v", layout.Browser, err))
				continue
			}
			for _, row := range rows {
				if !cookieDomainMatch(row.Host, host) {
					continue
				}
				valBytes, err := decryptChromeBlob(row.Encrypted, []byte(row.Value), ki.key)
				if err != nil {
					res.Skipped++
					if strings.Contains(err.Error(), "app-bound") || strings.Contains(err.Error(), "APPB") {
						res.Warnings = append(res.Warnings,
							"检测到 Chrome 127+ App-Bound 加密(v20)，需浏览器进程解密，已跳过；可改用「从文件导入 Cookie」")
					}
					continue
				}
				val := string(valBytes)
				if row.Name == "" || val == "" {
					continue
				}
				merged[row.Name] = val // 同名后写覆盖（更靠后的 profile 视为更新）
				if res.Source == "" {
					res.Source = fmt.Sprintf("%s · %s", layout.Browser, filepath.Base(profile))
					if ki.source != "" {
						res.Source += " · " + ki.source
					}
				}
			}
		}
	}

	// 去重后按 name 排序，保证 Header 稳定可比对。
	names := make([]string, 0, len(merged))
	for n := range merged {
		names = append(names, n)
	}
	sort.Strings(names)
	pairs := make([]string, 0, len(names))
	for _, n := range names {
		pairs = append(pairs, n+"="+merged[n])
	}

	if len(pairs) > 0 {
		res.Header = strings.Join(pairs, "; ")
		res.Count = len(pairs)
		// 贯通 sniffer / 下载 / 缓冲 / HLS/DASH，并记录归属域：
		// Cookie 只回发给同站请求，不泄漏给清单里的第三方 CDN（ScopedHeadersFor）。
		SetCookieFor(res.Domain, res.Header)
	} else {
		res.Warnings = append(res.Warnings, "本机 Chrome 中没有该站点的可用 Cookie（或全部无法解密）")
	}
	// 警告去重，避免多个 profile 报同一条。
	res.Warnings = dedupStrings(res.Warnings)
	return res, nil
}

// ExtractHost 从 URL 提取 host（供 UI 显示），失败返回空串。
func ExtractHost(rawURL string) string { return extractHost(rawURL) }

func extractHost(rawURL string) string {
	rawURL = strings.TrimSpace(rawURL)
	if rawURL == "" {
		return ""
	}
	if !strings.Contains(rawURL, "://") {
		rawURL = "https://" + rawURL
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return ""
	}
	h := strings.ToLower(u.Hostname())
	return strings.TrimSuffix(h, ".")
}

// chromeProfiles 枚举 User Data 下的 Default / Profile N 等 profile 目录。
func chromeProfiles(layout chromeLayout) []string {
	entries, err := os.ReadDir(layout.UserData)
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		name := e.Name()
		if name == "Default" || strings.HasPrefix(name, "Profile ") || name == "Guest Profile" {
			out = append(out, filepath.Join(layout.UserData, name))
		}
	}
	// Default 优先：多数用户的主登录态在那里。
	sort.SliceStable(out, func(i, j int) bool {
		return filepath.Base(out[i]) == "Default"
	})
	return out
}

// readChromeCookieRows 从 Cookie SQLite 库读取全部行（仅 host/name/value/encrypted_value）。
// Chrome 运行时会锁库，先连 WAL/SHM 一起复制到临时目录再读，避免 "database is locked"。
func readChromeCookieRows(dbPath, _ string) ([]chromeCookieRow, error) {
	tmp, err := os.MkdirTemp("", "vidpeek-ck-*")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmp)

	base := filepath.Base(dbPath)
	dst := filepath.Join(tmp, base)
	if err := copyFile(dbPath, dst); err != nil {
		return nil, err
	}
	for _, suffix := range []string{"-wal", "-shm"} {
		if _, e := os.Stat(dbPath + suffix); e == nil {
			_ = copyFile(dbPath+suffix, dst+suffix)
		}
	}

	dsn := "file:" + filepath.ToSlash(dst) + "?mode=ro"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	defer db.Close()

	// 某些版本列名略有差异，逐个容错查询。
	query := "SELECT host_key, name, COALESCE(value,''), COALESCE(encrypted_value,X'') FROM cookies"
	rows, err := db.Query(query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []chromeCookieRow
	for rows.Next() {
		var r chromeCookieRow
		if err := rows.Scan(&r.Host, &r.Name, &r.Value, &r.Encrypted); err != nil {
			continue
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	defer out.Close()
	buf := make([]byte, 64*1024)
	for {
		n, e := in.Read(buf)
		if n > 0 {
			if _, werr := out.Write(buf[:n]); werr != nil {
				return werr
			}
		}
		if e != nil {
			if e.Error() == "EOF" {
				break
			}
			return e
		}
	}
	return nil
}

// cookieDomainMatch 判断 Cookie 的 host_key 是否适用于目标 host。
// 规则：完全相等，或目标 host 是该域的子域（含前导点），排除 ".com" 这类过宽域。
func cookieDomainMatch(hostKey, target string) bool {
	h := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(hostKey), "."))
	t := strings.ToLower(strings.TrimSpace(target))
	if h == "" || t == "" {
		return false
	}
	if h == t {
		return true
	}
	if strings.Count(h, ".") < 1 {
		return false // 不允许 ".com" 之类的顶级域通配
	}
	return strings.HasSuffix(t, "."+h)
}

// DecryptGCMValue 解密 v10/v20 前缀的 AES-GCM blob。
// blob 布局：3 字节版本前缀 + 12 字节 nonce + 密文(含 16 字节 tag)。
// key 为 32 字节 AES-256 主密钥。
// Chrome 127+ 解密结果前 32 字节可能是元数据，用 cleanValue 择优剥离。
func DecryptGCMValue(blob, key []byte) ([]byte, error) {
	if len(blob) < 3+12+16 {
		return nil, fmt.Errorf("GCM blob 太短：%d 字节", len(blob))
	}
	prefix := string(blob[:3])
	if prefix == "v20" || strings.HasPrefix(string(blob[:4]), "APPB") {
		return nil, fmt.Errorf("app-bound encryption (v20/APPB) 需浏览器进程解密")
	}
	if prefix != "v10" && prefix != "v11" {
		return nil, fmt.Errorf("未知 GCM 前缀：%q", prefix)
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	nonce := blob[3 : 3+12]
	plain, err := gcm.Open(nil, nonce, blob[3+12:], nil)
	if err != nil {
		return nil, err
	}
	return cleanValue(plain), nil
}

// DecryptCBCValue 解密 v10/v11 前缀的 AES-128-CBC blob（macOS/Linux）。
// blob 布局：3 字节版本前缀 + 密文；IV 固定为 16 个空格；PKCS#7 去填充。
// key 为 16 字节 AES-128 密钥。
func DecryptCBCValue(blob, key []byte) ([]byte, error) {
	if len(blob) <= 3 {
		return nil, fmt.Errorf("CBC blob 太短：%d 字节", len(blob))
	}
	prefix := string(blob[:3])
	if prefix == "v20" || strings.HasPrefix(string(blob[:4]), "APPB") {
		return nil, fmt.Errorf("app-bound encryption (v20/APPB) 需浏览器进程解密")
	}
	if prefix != "v10" && prefix != "v11" {
		return nil, fmt.Errorf("未知 CBC 前缀：%q", prefix)
	}
	ct := blob[3:]
	if len(ct)%aes.BlockSize != 0 {
		return nil, fmt.Errorf("CBC 密文长度非块对齐：%d", len(ct))
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	iv := []byte("                ") // 16 个空格，Chromium 约定
	mode := cipher.NewCBCDecrypter(block, iv)
	plain := make([]byte, len(ct))
	mode.CryptBlocks(plain, ct)
	plain, err = pkcs7Unpad(plain)
	if err != nil {
		return nil, err
	}
	return cleanValue(plain), nil
}

// cleanValue 处理 Chrome 127+ 的 32 字节元数据前缀：
// 比较「原样」与「跳过 32 字节」两种候选，选可打印 UTF-8 比例更高的那个。
func cleanValue(plain []byte) []byte {
	if len(plain) <= 32 {
		return plain
	}
	full := printableRatio(plain)
	trimmed := printableRatio(plain[32:])
	if trimmed > full+0.15 {
		return plain[32:]
	}
	return plain
}

func printableRatio(b []byte) float64 {
	if len(b) == 0 {
		return 0
	}
	if !utf8.Valid(b) {
		return 0
	}
	good := 0
	for _, r := range string(b) {
		if r >= 0x20 && r != 0x7f {
			good += utf8.RuneLen(r)
		}
	}
	return float64(good) / float64(len(b))
}

func pkcs7Unpad(b []byte) ([]byte, error) {
	if len(b) == 0 {
		return nil, fmt.Errorf("空明文")
	}
	n := int(b[len(b)-1])
	if n < 1 || n > aes.BlockSize || n > len(b) {
		return nil, fmt.Errorf("非法 PKCS#7 填充：%d", n)
	}
	for _, c := range b[len(b)-n:] {
		if int(c) != n {
			return nil, fmt.Errorf("PKCS#7 填充校验失败")
		}
	}
	return b[:len(b)-n], nil
}

// decodeLocalStateKey 解析 Local State 里的 os_crypt.encrypted_key（去掉 DPAPI 前缀）。
// 仅做 base64 解码 + 去前缀，真正的 DPAPI 解密在平台文件里。
func decodeLocalStateKey(raw string) ([]byte, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, fmt.Errorf("Local State 缺少 os_crypt.encrypted_key")
	}
	data, err := base64.StdEncoding.DecodeString(raw)
	if err != nil {
		return nil, err
	}
	if strings.HasPrefix(string(data), "DPAPI") {
		return data[5:], nil
	}
	return data, nil
}

// readLocalStateKeyRaw 读取 User Data/Local State 中 os_crypt.encrypted_key 的原始字符串。
func readLocalStateKeyRaw(userData string) string {
	data, err := os.ReadFile(filepath.Join(userData, "Local State"))
	if err != nil {
		return ""
	}
	// 不用 encoding/json 全量解析，避免依赖整份 Local State 的结构；简单定位即可。
	s := string(data)
	idx := strings.Index(s, "\"encrypted_key\"")
	if idx < 0 {
		return ""
	}
	rest := s[idx+len("\"encrypted_key\""):]
	idx = strings.Index(rest, ":")
	if idx < 0 {
		return ""
	}
	rest = strings.TrimSpace(rest[idx+1:])
	if !strings.HasPrefix(rest, "\"") {
		return ""
	}
	rest = rest[1:]
	end := strings.Index(rest, "\"")
	if end < 0 {
		return ""
	}
	return rest[:end]
}

func dedupStrings(in []string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(in))
	for _, s := range in {
		if s == "" || seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, s)
	}
	return out
}

// chromeNowMicros 返回 Chrome 时间戳（1601 epoch 微秒），供后续按过期时间过滤扩展。
func chromeNowMicros() int64 {
	return (time.Now().Unix()+11644473600)*1_000_000 + int64(time.Now().Nanosecond())/1000
}
