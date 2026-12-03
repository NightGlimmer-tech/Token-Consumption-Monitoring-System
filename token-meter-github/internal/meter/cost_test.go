package meter

import "testing"

func TestCostMicro(t *testing.T) {
	p := Price{Input: 2_000_000, Output: 3_000_000, Cache: 500_000}
	got := CostMicro(p, 1000, 400, 500)
	// 600*2 + 400*0.5 + 500*3 = 1200 + 200 + 1500 = 2900
	if got != 2900 {
		t.Fatalf("cost = %d, want 2900", got)
	}
}

func TestCostCacheFallsBackToInput(t *testing.T) {
	p := Price{Input: 2_000_000, Output: 3_000_000}
	got := CostMicro(p, 1000, 400, 500)
	// 缓存单价为 0，400 个缓存 token 按输入价
	if got != 3500 {
		t.Fatalf("cost = %d, want 3500", got)
	}
}

func TestCostClampsCached(t *testing.T) {
	p := Price{Input: 1_000_000, Output: 1_000_000}
	got := CostMicro(p, 10, 50, 0)
	if got != 10 {
		t.Fatalf("cost = %d, want 10", got)
	}
}
