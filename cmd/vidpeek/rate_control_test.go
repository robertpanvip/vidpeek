package main

import "testing"

// 倍速档位：验证慢放 / 快放切换、越界钳制与一键重置。
// 不依赖 UI runtime：nil 句柄下 VideoRate 是安全的空操作。
func TestVideoRateStep(t *testing.T) {
	oldV, oldA := vidHandle, audHandle
	vidHandle, audHandle = nil, nil
	defer func() { vidHandle, audHandle = oldV, oldA }()
	oldIdx := rateStepIdx
	defer func() { rateStepIdx = oldIdx }()

	rateStepIdx = 3 // 1×
	if got := VideoRateStep(1); got != 1.25 {
		t.Fatalf("1× 快放一档应为 1.25，got %v", got)
	}
	if got := VideoRateStep(1); got != 1.5 {
		t.Fatalf("应到 1.5×，got %v", got)
	}
	if got := VideoRateStep(-1); got != 1.25 {
		t.Fatalf("慢放一档应回到 1.25×，got %v", got)
	}
	if got := VideoRateReset(); got != 1.0 {
		t.Fatalf("重置应为 1×，got %v", got)
	}
	if rateStepIdx != 3 {
		t.Fatalf("重置后下标应为 3，got %d", rateStepIdx)
	}

	rateStepIdx = 0
	if got := VideoRateStep(-1); got != 0.25 {
		t.Fatalf("最慢档应钳制在 0.25×，got %v", got)
	}
	rateStepIdx = len(rateSteps) - 1
	if got := VideoRateStep(1); got != 4.0 {
		t.Fatalf("最快档应钳制在 4×，got %v", got)
	}
}

// gPlaySec 存放后端实时进度，变速时用它锚定 seek，避免切倍速跳回开头。
func TestCurrentPlaySec(t *testing.T) {
	old := gPlaySec.Load()
	defer func() {
		if old == nil {
			// atomic.Value 无法清空，测试间用 NaN 之外的 0 代替“未设置”。
			gPlaySec.Store(float64(0))
		} else {
			gPlaySec.Store(old)
		}
	}()

	if got := currentPlaySec(); got != 0 {
		t.Fatalf("未设置时应返回 0，got %v", got)
	}
	gPlaySec.Store(float64(37.5))
	if got := currentPlaySec(); got != 37.5 {
		t.Fatalf("应返回缓存进度 37.5，got %v", got)
	}
}

// 档位表须覆盖慢放、正常、快放三段，且严格递增。
func TestRateStepsOrdered(t *testing.T) {
	if len(rateSteps) < 5 {
		t.Fatalf("档位太少，got %v", rateSteps)
	}
	hasSlow, hasNormal, hasFast := false, false, false
	for i, r := range rateSteps {
		if r <= 0 {
			t.Fatalf("档位必须为正数，got %v", r)
		}
		if i > 0 && r <= rateSteps[i-1] {
			t.Fatalf("档位须严格递增：%v", rateSteps)
		}
		switch {
		case r < 1:
			hasSlow = true
		case r == 1:
			hasNormal = true
		default:
			hasFast = true
		}
	}
	if !hasSlow || !hasNormal || !hasFast {
		t.Fatalf("须同时含慢放/1×/快放，got %v", rateSteps)
	}
	if rateSteps[rateStepIdx] != 1.0 {
		t.Fatalf("默认档位应为 1×，got %v", rateSteps[rateStepIdx])
	}
}
