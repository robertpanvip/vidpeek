package main

import (
	"strings"
	"testing"

	"github.com/robertpanvip/gox-core/runtime/scene"
)

// 播放中缓冲胶囊：buffering 且 playing 时 Stage 中央显示「缓冲中」；
// buffering 复位（画面恢复前进）后不再渲染。错误态（videoErr 非空）优先，
// 缓冲胶囊不得与「播放失败」覆盖层同屏。
func TestBufferingOverlayDuringPlayback(t *testing.T) {
	// 用例间状态隔离：跑完复位，避免污染同包其它用例
	reset := func() {
		buffering(false)
		playing(false)
		videoErr("")
		videoSrc("")
	}
	defer reset()

	findText := func(inst *scene.Instance, needle string) bool {
		var found bool
		var walk func(*scene.Node)
		walk = func(n *scene.Node) {
			if strings.Contains(n.Text, needle) {
				found = true
			}
			for _, c := range n.Children {
				walk(c)
			}
		}
		walk(inst.Root())
		return found
	}

	t.Run("缓冲中显示胶囊", func(t *testing.T) {
		reset()
		videoSrc("http://127.0.0.1:0/buf.mp4")
		buffering(true)
		playing(true)
		videoErr("")
		inst := Stage(scene.Props{})
		if !findText(inst, "缓冲中") {
			t.Error("buffering=true 且 playing 时舞台应渲染「缓冲中」胶囊")
		}
	})

	t.Run("画面恢复后消失", func(t *testing.T) {
		reset()
		videoSrc("http://127.0.0.1:0/buf.mp4")
		buffering(false)
		playing(true)
		inst := Stage(scene.Props{})
		if findText(inst, "缓冲中") {
			t.Error("buffering=false 时不应渲染缓冲胶囊")
		}
	})

	t.Run("暂停不显示", func(t *testing.T) {
		reset()
		videoSrc("http://127.0.0.1:0/buf.mp4")
		buffering(true)
		playing(false)
		inst := Stage(scene.Props{})
		if findText(inst, "缓冲中") {
			t.Error("暂停状态下不应渲染缓冲胶囊")
		}
	})

	t.Run("错误态优先于缓冲", func(t *testing.T) {
		reset()
		videoSrc("http://127.0.0.1:0/buf.mp4")
		buffering(true)
		playing(true)
		videoErr("视频长时间未出画面")
		inst := Stage(scene.Props{})
		if findText(inst, "缓冲中") {
			t.Error("videoErr 非空时缓冲胶囊不得与错误覆盖层同屏")
		}
	})
}
