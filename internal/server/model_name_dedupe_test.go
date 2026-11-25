package server

import "testing"

// TestDisambiguatePromoNames 同域同名的优惠模型补标签，其余一个不动（issue #286：
// hy4flash 与 hy4flash-free 都叫「Hy4 flash」，一个 x0.03 一个 0 分）。
func TestDisambiguatePromoNames(t *testing.T) {
	list := []map[string]any{
		{"id": "cn:hy4flash-free", "name": "Hy4 flash", "promo_label": "限时免费"},
		{"id": "cn:hy4flash", "name": "Hy4 flash"},
		{"id": "cn:glm-5.2", "name": "GLM-5.2", "promo_label": "夜间折扣"},                 // 同域无重名：不动
		{"id": "global:hy4flash-free", "name": "Hy4 flash", "promo_label": "Free now"}, // 跨域同名：不动
	}
	disambiguatePromoNames(list)
	if got := list[0]["name"]; got != "Hy4 flash（限时免费）" {
		t.Fatalf("免费版应带上标签以便区分，got %v", got)
	}
	if got := list[1]["name"]; got != "Hy4 flash" {
		t.Fatalf("付费版不该被改名，got %v", got)
	}
	if got := list[2]["name"]; got != "GLM-5.2" {
		t.Fatalf("无同名兄弟时不该改名，got %v", got)
	}
	if got := list[3]["name"]; got != "Hy4 flash" {
		t.Fatalf("跨域同名不该改名，got %v", got)
	}
}

// id 与 name 都没变形的条目（无冒号前缀、无 name）不能 panic。
func TestDisambiguatePromoNamesHandlesOddEntries(t *testing.T) {
	list := []map[string]any{
		{"id": "bare", "name": "Bare"},
		{"id": "bare", "name": "Bare", "promo_label": "限免"},
		{"id": "cn:noname", "promo_label": "限免"},
		{},
	}
	disambiguatePromoNames(list)
	if got := list[1]["name"]; got != "Bare（限免）" {
		t.Fatalf("同域重名应补标签，got %v", got)
	}
	if got := list[2]["name"]; got != nil {
		t.Fatalf("没有 name 的条目不该凭空造名字，got %v", got)
	}
}
