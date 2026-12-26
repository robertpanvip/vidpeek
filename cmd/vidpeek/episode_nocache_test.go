package main

// 切集不应再走全量下载（doCache）——旧实现要等整集落盘才 videoSrc，
// 点集后长时间停在「正在准备播放…」，表现为「不能播放且卡住」。
// 这里静态断言 SelectEpisodeAsync 源码已改为 StartEpisodePlayback 且不再调用 doCache。

import (
	"os"
	"strings"
	"testing"
)

func TestSelectEpisodeUsesImmediatePlayback(t *testing.T) {
	data, err := os.ReadFile("bridge.go")
	if err != nil {
		t.Fatal(err)
	}
	s := string(data)
	start := strings.Index(s, "func SelectEpisodeAsync(")
	if start < 0 {
		t.Fatal("找不到 SelectEpisodeAsync")
	}
	// 截取函数体到下一个顶层 func
	rest := s[start:]
	end := strings.Index(rest, "\nfunc ")
	if end > 0 {
		rest = rest[:end]
	}
	if !strings.Contains(rest, "startPlaybackWithToken") {
		t.Fatal("SelectEpisodeAsync 应使用 startPlaybackWithToken 立即起播（携带解析前持有的会话令牌）")
	}
	if !strings.Contains(rest, "token := beginPlayback()") {
		t.Fatal("SelectEpisodeAsync 必须保存 beginPlayback 返回的令牌并在解析后校验（评审 P1：防止慢解析旧集覆盖新集）")
	}
	if strings.Contains(rest, "doCache") {
		t.Fatal("SelectEpisodeAsync 不应再走 doCache 全量下载（会等整集落盘才播放，表现为卡住）")
	}
	if !strings.Contains(rest, "CancelFetch()") {
		t.Fatal("切集应取消上一集下载，避免旧任务拖住新集起播")
	}
	t.Log("切集链路：立即起播 + 取消旧下载，已确认")
}
