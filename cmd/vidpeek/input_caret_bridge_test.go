package main

import "testing"

// TestInputLocalX 验证点击绝对 x → 输入框文本起点局部 x 的换算。
// UrlInput 无图标、padding=6、border=0.5；box.x=100 时文本起点在 106.5。
func TestInputLocalX(t *testing.T) {
	cases := []struct {
		name                            string
		absX, boxX, padLeft, borderLeft float64
		hasIcon                         bool
		want                            float64
	}{
		{"文本起点", 106.5, 100, 6, 0.5, false, 0},
		{"第2字符处", 113.65, 100, 6, 0.5, false, 7.15},
		{"左侧越界clamp", 100, 100, 6, 0.5, false, 0},
		{"带图标额外扣15", 121.5, 100, 6, 0.5, true, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := inputLocalX(tc.absX, tc.boxX, tc.padLeft, tc.borderLeft, tc.hasIcon)
			if got < tc.want-0.01 || got > tc.want+0.01 {
				t.Errorf("inputLocalX(%v,%v,%v,%v,%v) = %v, want %v",
					tc.absX, tc.boxX, tc.padLeft, tc.borderLeft, tc.hasIcon, got, tc.want)
			}
		})
	}
}
