package main

// 历史解析记录回归测试：去重置顶、限量、持久化、清空。

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/robertpanvip/gox-core/runtime/signal"
)

func TestParseHistoryPersistAndDedup(t *testing.T) {
	t.Setenv("GX_HISTORY_FILE", filepath.Join(t.TempDir(), "history.json"))
	oldPost := signal.SetUIPost(signal.SyncPoster)
	defer signal.SetUIPost(oldPost)

	ClearParseHistory()
	if len(historyItems()) != 0 {
		t.Fatalf("清空后应无历史, got %d", len(historyItems()))
	}

	AddParseHistory("https://a.example/page", "站点A")
	AddParseHistory("https://b.example/page", "站点B")
	AddParseHistory("https://a.example/page", "站点A新标题") // 去重：A 移到置顶并更新标题

	items := historyItems()
	if len(items) != 2 {
		t.Fatalf("去重后应 2 条, got %d: %+v", len(items), items)
	}
	if items[0].URL != "https://a.example/page" || items[0].Title != "站点A新标题" {
		t.Fatalf("重复 URL 应去重置顶并更新标题: %+v", items)
	}
	if items[1].URL != "https://b.example/page" {
		t.Fatalf("旧记录应保留: %+v", items)
	}

	// 限量 30：连续灌 40 个新 URL，历史不得无限增长。
	for i := 0; i < 40; i++ {
		AddParseHistory(fmt.Sprintf("https://x.example/%d", i), "x")
	}
	if len(historyItems()) > 30 {
		t.Fatalf("历史应限量 30 条, got %d", len(historyItems()))
	}

	// 持久化：重新从磁盘载入应读回同样内容（文件是唯一真源）。
	LoadParseHistory()
	if len(historyItems()) != 30 {
		t.Fatalf("LoadParseHistory 应从文件读回 30 条, got %d", len(historyItems()))
	}
	if historyItems()[0].URL != "https://x.example/39" {
		t.Fatalf("最新记录应置顶: %+v", historyItems()[0])
	}

	// 清空：signal 与文件都清。
	ClearParseHistory()
	if len(historyItems()) != 0 {
		t.Fatalf("清空后应无历史, got %d", len(historyItems()))
	}
	data, err := os.ReadFile(os.Getenv("GX_HISTORY_FILE"))
	if err != nil {
		t.Fatalf("清空后历史文件应存在（写回空数组）: %v", err)
	}
	if strings.Contains(string(data), "x.example") {
		t.Fatalf("清空后文件不应残留记录: %s", data)
	}
}

// TestParseHistoryFilePermissions 回归（评审 P2）：历史 URL 可能携带访问令牌/
// 签名等敏感参数，文件 0600、目录 0700——同机其他用户不可读。
func TestParseHistoryFilePermissions(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("GX_HISTORY_FILE", filepath.Join(dir, "sub", "history.json"))
	oldPost := signal.SetUIPost(signal.SyncPoster)
	defer signal.SetUIPost(oldPost)

	ClearParseHistory()
	AddParseHistory("https://a.example/page?token=secret", "带签名")

	// MkdirAll 只创建最后一级 sub（TempDir 本身是 0700 由系统保证），
	// 这里断言的是我们创建的那一级与文件本身。
	fi, err := os.Stat(dir + "/sub")
	if err != nil {
		t.Fatalf("历史目录应存在: %v", err)
	}
	if perm := fi.Mode().Perm(); perm&0o077 != 0 {
		t.Fatalf("历史目录权限过宽: %v（应为 0700）", perm)
	}
	fm, err := os.Stat(os.Getenv("GX_HISTORY_FILE"))
	if err != nil {
		t.Fatalf("历史文件应存在: %v", err)
	}
	if perm := fm.Mode().Perm(); perm&0o077 != 0 {
		t.Fatalf("历史文件权限过宽: %v（应为 0600）", perm)
	}
}
