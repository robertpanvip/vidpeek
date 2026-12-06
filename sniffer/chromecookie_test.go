package sniffer

import (
	"crypto/aes"
	"crypto/cipher"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"

	_ "modernc.org/sqlite"
)

func TestCookieDomainMatch(t *testing.T) {
	cases := []struct {
		host, target string
		want         bool
	}{
		{"omofuna.com", "omofuna.com", true},
		{".omofuna.com", "www.omofuna.com", true},
		{".omofuna.com", "omofuna.com", true},
		{"www.omofuna.com", "omofuna.com", false}, // 子域 Cookie 不适用于父域
		{".com", "omofuna.com", false},            // 过宽域拒绝
		{"example.com", "notexample.com", false},
		{"EXAMPLE.COM", "www.example.com", true},
	}
	for _, c := range cases {
		if got := cookieDomainMatch(c.host, c.target); got != c.want {
			t.Errorf("cookieDomainMatch(%q, %q) = %v, want %v", c.host, c.target, got, c.want)
		}
	}
}

func TestExtractHost(t *testing.T) {
	cases := map[string]string{
		"https://www.omofuna.com/anime/1/play/1/50.html": "www.omofuna.com",
		"omofuna.com/path":                              "omofuna.com",
		"http://192.168.1.1:8080/v.mp4":                "192.168.1.1",
		"":                                              "",
	}
	for in, want := range cases {
		if got := extractHost(in); got != want {
			t.Errorf("extractHost(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestDecryptGCMValue(t *testing.T) {
	key := make([]byte, 32)
	for i := range key {
		key[i] = byte(i)
	}
	plain := []byte("session_token=abc123")
	blob := makeGCMBlob(t, key, plain, false)

	got, err := DecryptGCMValue(blob, key)
	if err != nil {
		t.Fatalf("DecryptGCMValue error: %v", err)
	}
	if string(got) != string(plain) {
		t.Errorf("got %q, want %q", got, plain)
	}

	// v20 前缀应降级报错
	blob[0], blob[1], blob[2] = 'v', '2', '0'
	if _, err := DecryptGCMValue(blob, key); err == nil || !strings.Contains(err.Error(), "app-bound") {
		t.Errorf("v20 应报 app-bound 错误，got %v", err)
	}
}

func TestDecryptGCMValueStrip32(t *testing.T) {
	key := make([]byte, 32)
	plain := []byte("vip=1; uid=8888")
	// Chrome 127+ 解密结果前 32 字节是不可打印元数据。
	prefixed := append([]byte{0x00, 0x01, 0x02, 0xff, 0xfe}, make([]byte, 27)...)
	prefixed = append(prefixed, plain...)
	blob := makeGCMBlob(t, key, prefixed, false)

	got, err := DecryptGCMValue(blob, key)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(plain) {
		t.Errorf("32字节元数据应被剥离，got %q want %q", got, plain)
	}
}

func TestDecryptCBCValue(t *testing.T) {
	key := make([]byte, 16)
	for i := range key {
		key[i] = byte(i + 1)
	}
	plain := []byte("ck=hello_world; a=1")
	blob := makeCBCBlob(t, key, plain, false)

	got, err := DecryptCBCValue(blob, key)
	if err != nil {
		t.Fatalf("DecryptCBCValue error: %v", err)
	}
	if string(got) != string(plain) {
		t.Errorf("got %q, want %q", got, plain)
	}

	// 错误密钥应解密失败（填充校验）。
	badKey := make([]byte, 16)
	if _, err := DecryptCBCValue(blob, badKey); err == nil {
		t.Errorf("错误密钥应导致填充校验失败")
	}
}

// makeGCMBlob 构造 v10 + nonce + AES-256-GCM 密文；strip 预留参数便于扩展。
func makeGCMBlob(t *testing.T, key []byte, plain []byte, _ bool) []byte {
	t.Helper()
	block, err := aes.NewCipher(key)
	if err != nil {
		t.Fatal(err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		t.Fatal(err)
	}
	nonce := []byte("0123456789ab") // 12 字节
	out := append([]byte("v10"), nonce...)
	return gcm.Seal(out, nonce, plain, nil)
}

// makeCBCBlob 构造 v10 + AES-128-CBC 密文，IV 为 16 个空格，PKCS#7 填充。
func makeCBCBlob(t *testing.T, key []byte, plain []byte, _ bool) []byte {
	t.Helper()
	block, err := aes.NewCipher(key)
	if err != nil {
		t.Fatal(err)
	}
	padLen := aes.BlockSize - len(plain)%aes.BlockSize
	padded := make([]byte, len(plain)+padLen)
	copy(padded, plain)
	for i := len(plain); i < len(padded); i++ {
		padded[i] = byte(padLen)
	}
	iv := []byte("                ")
	mode := cipher.NewCBCEncrypter(block, iv)
	ct := make([]byte, len(padded))
	mode.CryptBlocks(ct, padded)
	return append([]byte("v10"), ct...)
}

// TestSyncChromeCookiesEndToEnd 构造一个假的 Chrome profile + SQLite Cookie 库，
// 通过 GX_CHROME_USER_DATA 覆盖路径，验证端到端读取/过滤/注入。
func TestSyncChromeCookiesEndToEnd(t *testing.T) {
	// 保存并恢复全局 Header，避免污染其它测试。
	old := GlobalHeaders()
	defer func() {
		ClearGlobalHeaders()
		SetGlobalHeaders(old)
	}()
	ClearGlobalHeaders()

	tmp := t.TempDir()
	profile := filepath.Join(tmp, "Default")
	if err := os.MkdirAll(profile, 0755); err != nil {
		t.Fatal(err)
	}
	dbPath := filepath.Join(profile, "Cookies")
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`CREATE TABLE cookies (host_key TEXT, name TEXT, value TEXT, encrypted_value BLOB)`)
	if err != nil {
		t.Fatal(err)
	}
	inserts := []struct{ h, n, v string }{
		{".omofuna.com", "session", "s123"},
		{"omofuna.com", "uid", "u456"},
		{".other.com", "secret", "should_not_appear"},
	}
	for _, in := range inserts {
		if _, err := db.Exec(`INSERT INTO cookies VALUES (?,?,?,?)`, in.h, in.n, in.v, []byte{}); err != nil {
			t.Fatal(err)
		}
	}
	db.Close()

	t.Setenv("GX_CHROME_USER_DATA", tmp)

	res, err := SyncChromeCookies("https://www.omofuna.com/anime/4d99/play/1/50.html")
	if err != nil {
		t.Fatalf("SyncChromeCookies error: %v", err)
	}
	if res.Count != 2 {
		t.Errorf("期望 2 个 Cookie，got %d (header=%q warnings=%v)", res.Count, res.Header, res.Warnings)
	}
	if !strings.Contains(res.Header, "session=s123") || !strings.Contains(res.Header, "uid=u456") {
		t.Errorf("Cookie 头缺少命中项：%q", res.Header)
	}
	if strings.Contains(res.Header, "secret") {
		t.Errorf("跨域 Cookie 不应出现：%q", res.Header)
	}
	if res.Domain != "www.omofuna.com" {
		t.Errorf("Domain = %q", res.Domain)
	}
	// 验证已注入全局 Header。
	if got := GlobalHeaders()["Cookie"]; got != res.Header {
		t.Errorf("全局 Cookie 未注入：got %q want %q", got, res.Header)
	}
}
