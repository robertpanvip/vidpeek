package main

// 剧集导航端到端：本地服务提供「剧集索引页（第1集/第2集链接）+ 各集播放页（含 video 源）」，
// 走 sniffer.FetchEpisodes 提取剧集 → 选中某集 → ParsePage 抓该集页拿到视频源，
// 验证「上一集/下一集」的数据链路端到端可用（不触发真实下载）。

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestEpisodeNavigationEndToEnd(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/show":
			// 剧集索引页：第1集/第2集 + 一个非集数链接（应被忽略）。
			fmt.Fprint(w, `<html><div class="playlist">
				<a href="/play/1.html">第1集</a>
				<a href="/play/2.html">第2集</a>
				<a href="/about">关于</a>
			</div></html>`)
		case "/play/1.html":
			fmt.Fprint(w, `<video src="/media/ep1.mp4"></video>`)
		case "/play/2.html":
			fmt.Fprint(w, `<video src="/media/ep2.m3u8"></video>`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	// 1) 解析剧集列表
	eps, err := FetchEpisodes(srv.URL + "/show")
	if err != nil {
		t.Fatalf("FetchEpisodes 失败: %v", err)
	}
	if len(eps) != 2 || eps[0].Index != 1 || eps[1].Index != 2 {
		t.Fatalf("剧集解析错误: %+v", eps)
	}
	t.Logf("解析到 %d 集: %s / %s", len(eps), eps[0].Title, eps[1].Title)

	// 2) 选中第 2 集（模拟「下一集」）：抓该集页拿视频源
	chosen := eps[1]
	if chosen.IsDirect {
		t.Fatalf("剧集页不应是直链: %+v", chosen)
	}
	// 用 ParsePage 抓该集页面（与 SelectEpisodeAsync 内部一致）
	entries, err := ParsePage(chosen.URL)
	if err != nil {
		t.Fatalf("抓第2集页面失败: %v", err)
	}
	if len(entries) != 1 || entries[0].Format != "m3u8" {
		t.Fatalf("第2集视频源解析错误: %+v", entries)
	}
	if want := srv.URL + "/media/ep2.m3u8"; entries[0].URL != want {
		t.Fatalf("视频源地址错误: got %s, want %s", entries[0].URL, want)
	}
	t.Logf("第2集视频源: %s (%s)", entries[0].URL, entries[0].Format)

	// 3) 回到第 1 集（模拟「上一集」）
	entries1, err := ParsePage(eps[0].URL)
	if err != nil || len(entries1) != 1 || entries1[0].Format != "mp4" {
		t.Fatalf("第1集视频源解析错误: %+v err=%v", entries1, err)
	}
	if want := srv.URL + "/media/ep1.mp4"; entries1[0].URL != want {
		t.Fatalf("第1集地址错误: %s", entries1[0].URL)
	}
}
