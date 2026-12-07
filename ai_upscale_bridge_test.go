package main

import (
    "encoding/json"
    "path/filepath"
    "testing"
)

func TestAIDestFor(t *testing.T) {
    got := AIDestFor("/home/u/Videos/video.mp4")
    want := "/home/u/Videos/video.ai2x.mp4"
    if got != want { t.Fatalf("AIDestFor = %q, want %q", got, want) }
    if g := AIDestFor("/a/b/movie"); g != "/a/b/movie.ai2x" { t.Fatalf("no-ext = %q", g) }
}

func TestJSONLine(t *testing.T) {
    out := "WARNING blah\nPROBE {\"cuda\":true,\"device\":\"RTX 4090\"}\nINFO done\n"
    got := jsonLine(out, "PROBE")
    if got != "{\"cuda\":true,\"device\":\"RTX 4090\"}" { t.Fatalf("jsonLine = %q", got) }
    if jsonLine(out, "DONE") != "" { t.Fatal("expected empty DONE") }
}

func TestFirstLine(t *testing.T) {
    if got := firstLine("err line1\nline2"); got != "err line1" { t.Fatalf("firstLine = %q", got) }
    if got := firstLine("  single  "); got != "single" { t.Fatalf("firstLine trim = %q", got) }
}

func TestProbeParse(t *testing.T) {
    // 验证 --probe 的真实输出结构能被 aiProbe 正确解码
    out := `PROBE {"python":"3.11","torch":"2.15","cuda":false,"device":"","vram_gb":0,"model":true,"model_path":"/m.pth","ffmpeg":true,"ffprobe":true,"error":""}`
    line := jsonLine(out, "PROBE")
    var pr aiProbe
    if err := json.Unmarshal([]byte(line), &pr); err != nil { t.Fatal(err) }
    if !pr.Model || !pr.FFmpeg || pr.CUDA { t.Fatalf("bad parse: %+v", pr) }
    if filepath.Ext(AIDestFor("x.mp4")) != ".mp4" { t.Fatal("dest ext lost") }
}

func TestFindPythonAndScript(t *testing.T) {
    // 环境里应有 python 与 ai_upscale.py（同目录）
    if findPython() == "" { t.Fatal("findPython empty") }
    if aiScript() == "" { t.Fatal("aiScript empty") }
}
