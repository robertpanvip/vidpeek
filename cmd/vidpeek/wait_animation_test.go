package main

import (
	"strings"
	"testing"

	"github.com/robertpanvip/gox-core/runtime/scene"
)

// 等待动画的 rotate 关键帧必须挂在真正绘制图元的 img 节点上。
// Rust 后端 transform 只作用于节点自身图元、不继承子树：挂在空 div 上时
// 亮弧不会旋转（曾导致「解析中」圆环静止）。此测试防止动画被挪回包装层。
func TestWaitAnimationRotateOnDrawnImage(t *testing.T) {
	cases := []struct {
		name string
		inst *scene.Instance
	}{
		{"LoadingOrb", p_LoadingOrb(scene.Props{"title": "正在解析片源…", "sub": "test"})},
		{"SpinnerRing", p_SpinnerRing(scene.Props{})},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var found bool
			var walk func(*scene.Node)
			walk = func(n *scene.Node) {
				if n.Kind == "img" {
					anim, _ := n.Props[scene.PropAnimation].(string)
					kf, _ := n.Props[scene.PropAnimationKeyframes].(string)
					if strings.Contains(anim, "ms") && strings.Contains(kf, "rotate(360deg)") {
						found = true
					}
				}
				for _, c := range n.Children {
					walk(c)
				}
			}
			walk(tc.inst.Root())
			if !found {
				t.Error("旋转关键帧应挂在 img 节点（有图元）上，而不是空的包装 div 上")
			}
		})
	}
}
