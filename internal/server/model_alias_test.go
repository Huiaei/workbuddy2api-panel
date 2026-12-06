package server

import (
	"reflect"
	"testing"
)

// 跨域别名条目的合并口径：能力与上限取「两域都能兑现」的部分（保守），
// 牌价原文照抄、不同则附明细，优惠只在两域同一活动时透出。
func TestMergeRealmEntriesTakesConservativeSide(t *testing.T) {
	cn := map[string]any{
		"id":                          "cn:m1",
		"name":                        "M1",
		"context_length":              int64(1000000),
		"max_output_tokens":           128000,
		"supports_images":             true,
		"supports_tool_call":          true,
		"supports_reasoning":          true,
		"reasoning_supported_efforts": []string{"low", "high"},
		"reasoning_default_effort":    "high",
		"credits":                     "x0.03",
		"promo_label":                 "限时免费",
		"promo_active":                true,
	}
	gl := map[string]any{
		"id":                          "global:m1",
		"name":                        "M1 global",
		"context_length":              int64(200000),
		"max_output_tokens":           64000,
		"supports_tool_call":          true,
		"reasoning_supported_efforts": []string{"medium", "high"},
		"reasoning_default_effort":    "medium",
		"credits":                     "x0.01",
	}
	got := mergeRealmEntries("m1", cn, gl)

	if got["id"] != "all:m1" {
		t.Errorf("id=%v want all:m1", got["id"])
	}
	if got["context_length"] != int64(200000) {
		t.Errorf("context_length=%v want 200000（取两域较小值）", got["context_length"])
	}
	if got["max_output_tokens"] != 64000 {
		t.Errorf("max_output_tokens=%v want 64000", got["max_output_tokens"])
	}
	if _, ok := got["supports_images"]; ok {
		t.Errorf("supports_images 不该透出（global 不支持图片）：%v", got["supports_images"])
	}
	if got["supports_tool_call"] != true {
		t.Errorf("supports_tool_call 应为 true（两侧都支持）")
	}
	if _, ok := got["supports_reasoning"]; ok {
		t.Errorf("supports_reasoning 不该透出（global 未声明）")
	}
	if eff, _ := got["reasoning_supported_efforts"].([]string); !reflect.DeepEqual(eff, []string{"high"}) {
		t.Errorf("档位交集=%v want [high]", got["reasoning_supported_efforts"])
	}
	if got["reasoning_default_effort"] != "high" {
		t.Errorf("默认档位=%v want high（cn 的默认在交集里）", got["reasoning_default_effort"])
	}
	if got["credits"] != "x0.03" {
		t.Errorf("credits=%v want x0.03（牌价照抄 cn）", got["credits"])
	}
	byRealm, _ := got["credits_by_realm"].(map[string]any)
	if byRealm["cn"] != "x0.03" || byRealm["global"] != "x0.01" {
		t.Errorf("credits_by_realm=%v want cn x0.03 / global x0.01", byRealm)
	}
	if _, ok := got["promo_label"]; ok {
		t.Errorf("两域不是同一活动时不该透出 promo_label")
	}
	mod, _ := got["modalities"].(map[string]any)
	if in, _ := mod["input"].([]string); !reflect.DeepEqual(in, []string{"text"}) {
		t.Errorf("modalities.input=%v want [text]（与能力旗标一致）", mod["input"])
	}
	if realms, _ := got["realms"].([]string); !reflect.DeepEqual(realms, []string{"cn", "global"}) {
		t.Errorf("realms=%v want [cn global]", got["realms"])
	}
}

func TestMergeRealmEntriesKeepsImageWhenBothSupport(t *testing.T) {
	cn := map[string]any{"id": "cn:m1", "supports_images": true, "credits": "x0.02"}
	gl := map[string]any{"id": "global:m1", "supports_images": true, "credits": "x0.02"}
	got := mergeRealmEntries("m1", cn, gl)
	if got["supports_images"] != true {
		t.Errorf("两侧都支持图片时应透出 supports_images")
	}
	mod, _ := got["modalities"].(map[string]any)
	if in, _ := mod["input"].([]string); !reflect.DeepEqual(in, []string{"text", "image"}) {
		t.Errorf("modalities.input=%v want [text image]", mod["input"])
	}
	if _, ok := got["credits_by_realm"]; ok {
		t.Errorf("牌价相同时不该附明细：%v", got["credits_by_realm"])
	}
}

func TestAllRealmModelsOnlyCommonAndSorted(t *testing.T) {
	out := []map[string]any{
		{"id": "cn:zzz"},
		{"id": "cn:aaa"},
		{"id": "cn:only-cn"},
		{"id": "global:aaa"},
		{"id": "global:zzz"},
		{"id": "global:only-gl"},
	}
	got := allRealmModels(out, map[string]struct{}{})
	var ids []string
	for _, e := range got {
		if id, _ := e["id"].(string); len(id) > 4 && id[:4] == "all:" {
			ids = append(ids, id)
		}
	}
	want := []string{"all:aaa", "all:zzz"}
	if !reflect.DeepEqual(ids, want) {
		t.Errorf("all: 条目=%v want %v（只合并两域共有的，且按名排序）", ids, want)
	}
	if len(got) != len(out)+2 {
		t.Errorf("条目数=%d want %d", len(got), len(out)+2)
	}
}

func TestAllRealmModelsRespectsHidden(t *testing.T) {
	out := []map[string]any{
		{"id": "cn:m1"}, {"id": "global:m1"},
		{"id": "cn:m2"}, {"id": "global:m2"},
		{"id": "cn:m3"}, {"id": "global:m3"},
	}
	got := allRealmModels(out, map[string]struct{}{
		"all:m1":    {}, // 单独藏 all:
		"cn:m2":     {}, // 只藏一域：all: 仍然有意义
		"global:m3": {}, // 同上
	})
	seen := map[string]bool{}
	for _, e := range got {
		id, _ := e["id"].(string)
		seen[id] = true
	}
	if seen["all:m1"] {
		t.Errorf("all:m1 被显式藏住，不该出现")
	}
	if !seen["all:m2"] || !seen["all:m3"] {
		t.Errorf("只藏一域时 all: 应保留：%v", seen)
	}
}

func TestModelHidden(t *testing.T) {
	hidden := map[string]struct{}{"all:x": {}, "cn:y": {}, "global:z": {}}
	cases := []struct {
		name     string
		realm    string
		bare     string
		anyRealm bool
		want     bool
	}{
		{"all: 被显式藏", "cn", "x", true, true},
		{"all: 但只看具体域时不算", "global", "x", false, false},
		{"两域都藏 → all: 也没意义", "cn", "y", true, true}, // cn:y 命中
		{"具体域命中", "global", "z", false, true},
		{"未命中", "cn", "free", true, false},
	}
	for _, c := range cases {
		if got := modelHidden(hidden, c.realm, c.bare, c.anyRealm); got != c.want {
			t.Errorf("%s: modelHidden(%q,%q,%v)=%v want %v", c.name, c.realm, c.bare, c.anyRealm, got, c.want)
		}
	}
	// 空黑名单是热路径：必须零成本返回 false。
	if modelHidden(nil, "cn", "x", true) {
		t.Errorf("空黑名单不该拦任何请求")
	}
}
