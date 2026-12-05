package sniffer

import (
	"crypto/aes"
	"crypto/cipher"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
)

// TestResolveMaccms 用本地服务模拟苹果 CMS 加密链路：
// 页面 -> player_aaaa/d4ddy -> /static/player/mp4.js -> /player/ iframe -> playData -> AES 直链。
func TestResolveMaccms(t *testing.T) {
	secretLink := "https://cdn.example.net/video/mushenji/ep50.mp4?token=abc"
	iv := []byte("0123456789abcdef")
	// PKCS7 + AES-CBC 加密假直链，作为 playData 的密文。
	block, _ := aes.NewCipher([]byte(maccmsKey))
	pt := []byte(secretLink)
	pad := aes.BlockSize - len(pt)%aes.BlockSize
	for i := 0; i < pad; i++ {
		pt = append(pt, byte(pad))
	}
	ct := make([]byte, len(pt))
	cipher.NewCBCEncrypter(block, iv).CryptBlocks(ct, pt)
	cipherB64 := base64.StdEncoding.EncodeToString(ct)
	ivHex := hex.EncodeToString(iv)

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/play/1/50.html":
			body := fmt.Sprintf(`<html><script>
var player_aaaa={"flag":"play","url":"%%66%%33%%61%%37%%35%%39%%32%%30%%37%%62%%38%%32%%37%%31%%35%%65%%34%%66%%39%%63%%66%%37%%66%%30%%61%%38%%30%%65%%61%%32%%65%%34%%5F%%32","from":"mp4","id":"abc","sid":1,"nid":50,"vod_data":{"vod_name":"\u7267\u795e\u8bb0"}};
var d4ddy={"path":"","dmid":"15111","url":"www.omofuna.com"};
</script><script src="/static/player/mp4.js"></script></html>`)
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			fmt.Fprint(w, body)
		case r.URL.Path == "/static/player/mp4.js":
			// 播放器域名指向本地测试服务器。
			fmt.Fprintf(w, `(function(){var MacPlayer={};MacPlayer.Html='<iframe src="%s/player/?url=x">';})();`, srv.URL)
		case r.URL.Path == "/player/":
			fmt.Fprintf(w, `<html><script>var art=new Artplayer({url: playData('%s','%s')});</script></html>`, cipherB64, ivHex)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	page := srv.URL + "/play/1/50.html"
	entries, err := Fetch(page, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) == 0 {
		t.Fatal("应解析出 1 条加密直链，实际为 0")
	}
	got := entries[0]
	if got.URL != secretLink {
		t.Fatalf("解密结果错误:\n got=%s\nwant=%s", got.URL, secretLink)
	}
	if got.Source != "encrypted" {
		t.Fatalf("来源应为 encrypted, got %s", got.Source)
	}
	if got.Format != "mp4" {
		t.Fatalf("格式应为 mp4, got %s", got.Format)
	}
}

func TestAesCBCDecryptBadInput(t *testing.T) {
	if _, err := aesCBCDecrypt("not-base64!!", "0123456789abcdef", maccmsKey); err == nil {
		t.Fatal("非法 base64 应报错")
	}
	if _, err := aesCBCDecrypt(base64.StdEncoding.EncodeToString([]byte("short")), "zz", maccmsKey); err == nil {
		t.Fatal("非法 IV/长度应报错")
	}
}

func TestUnescapePercent(t *testing.T) {
	in := "%66%33%61%37%35%39%32%30%37%62%38%32%37%31%35%65%34%66%39%63%66%37%66%30%61%38%30%65%61%32%65%34%5F%32"
	want := "f3a759207b82715e4f9cf7f0a80ea2e4_2"
	if got := unescapePercent(in); got != want {
		t.Fatalf("got=%s want=%s", got, want)
	}
	// 校验它能作为 URL 组件正常编码
	if url.QueryEscape(want) == "" {
		t.Fatal("unreachable")
	}
}
