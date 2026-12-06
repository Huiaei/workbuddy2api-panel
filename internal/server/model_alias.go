package server

import (
	"sort"
	"strings"
)

// 跨域别名条目（"all:<model>"）的构造规则。
//
// 为什么用「取交集/取小值」而不是「取并集」：all: 的含义是「网关可能把我送到
// 任一域」，所以对外声明的能力必须是**两域都能兑现**的部分。宣称支持图片而
// 被分流到不支持图片的那一侧，下游会先让用户选图、再在请求里撞一次失败——
// 比不宣称更糟。同理上下文窗口取两侧较小值：按大的宣称会让客户端把超出较短
// 一侧的上下文发上去，直接触发上游截断/报错。
//
// 例外是余额与用量类字段：credits 是牌价（两侧不同就原文列出，并附
// credits_by_realm 明细），不参与「取小」。

// mergeRealmEntries 把同一模型的两域条目合并成一条 all: 条目。
func mergeRealmEntries(name string, cn, gl map[string]any) map[string]any {
	e := map[string]any{
		"id":       realmAliasPrefix + ":" + name,
		"object":   "model",
		"created":  1753600000,
		"owned_by": "workbuddy",
		// realms 让下游能看出这条是「两域都有」而不是某一域的新模型。
		"realms": []string{"cn", "global"},
	}

	// 文本字段：cn 优先（历史上面板与客户端都以 cn 目录为主），缺则取 global。
	for _, k := range []string{"name", "description", "vendor", "tags", "reasoning_summary"} {
		if v, ok := cn[k]; ok {
			e[k] = v
			continue
		}
		if v, ok := gl[k]; ok {
			e[k] = v
		}
	}

	// 上限类：两侧都有的取较小值；只有一侧有就直取（另一侧没有约束）。
	for _, k := range []string{"context_length", "max_output_tokens", "max_allowed_size"} {
		if v, ok := minNumberField(cn, gl, k); ok {
			e[k] = v
		}
	}

	// 布尔能力：两侧都为真才声明（all: 可能落到任一侧）。
	for _, k := range []string{
		"supports_images", "supports_tool_call", "supports_reasoning",
		"only_reasoning", "can_disable_thinking", "is_default",
	} {
		if truthy(cn[k]) && truthy(gl[k]) {
			e[k] = true
		}
	}

	// 思考档位：取交集，顺序沿用 cn 的声明顺序。
	cnEfforts := stringSlice(cn["reasoning_supported_efforts"])
	glEfforts := stringSlice(gl["reasoning_supported_efforts"])
	if common := intersectStrings(cnEfforts, glEfforts); len(common) > 0 {
		e["supported_reasoning_levels"] = effortLevels(common)
		e["reasoning_supported_efforts"] = common
		def := ""
		if d, _ := cn["reasoning_default_effort"].(string); containsString(common, d) {
			def = d
		} else if d, _ := gl["reasoning_default_effort"].(string); containsString(common, d) {
			def = d
		} else {
			def = common[0]
		}
		e["reasoning_default_effort"] = def
		e["default_reasoning_level"] = def
	}

	// 牌价：两侧原文相同时照抄；不同则取 cn 原文并附明细，不编造统一价。
	cnCredits, cnHas := cn["credits"].(string)
	glCredits, glHas := gl["credits"].(string)
	switch {
	case cnHas && glHas && cnCredits == glCredits:
		e["credits"] = cnCredits
	case cnHas:
		e["credits"] = cnCredits
		if glHas {
			e["credits_by_realm"] = map[string]any{"cn": cnCredits, "global": glCredits}
		}
	case glHas:
		e["credits"] = glCredits
	}

	// 限时优惠只在两域是同一活动时透出（同 label 且同 factor）；否则宁可不说，
	// 否则「免费」被分流到没活动的域就是误导。
	if samePromo(cn, gl) {
		for _, k := range []string{"promo_label", "promo_active", "promo_note", "promo_factor"} {
			if v, ok := cn[k]; ok {
				e[k] = v
			} else if v, ok := gl[k]; ok {
				e[k] = v
			}
		}
	}

	// 多模态声明必须与上面的能力旗标一致（magpie 只认 modalities.input）。
	inputModalities := []string{"text"}
	if truthy(e["supports_images"]) {
		inputModalities = []string{"text", "image"}
	}
	e["modalities"] = map[string]any{"input": inputModalities, "output": []string{"text"}}
	e["input_modalities"] = inputModalities
	e["output_modalities"] = []string{"text"}
	return e
}

// allRealmModels 为两域共有的模型追加 "all:<name>" 条目，返回扩充后的列表。
//
// 顺序刻意排在 cn/global 之后并按键名排序：/v1/models 的 all: 段不随 map 遍历
// 抖动，客户端 diff 列表时不会看到假变化。
func allRealmModels(out []map[string]any, hidden map[string]struct{}) []map[string]any {
	cn := map[string]map[string]any{}
	gl := map[string]map[string]any{}
	for _, e := range out {
		id, _ := e["id"].(string)
		switch {
		case strings.HasPrefix(id, "cn:"):
			cn[strings.TrimPrefix(id, "cn:")] = e
		case strings.HasPrefix(id, "global:"):
			gl[strings.TrimPrefix(id, "global:")] = e
		}
	}
	names := make([]string, 0, len(cn))
	for name := range cn {
		if _, ok := gl[name]; !ok {
			continue
		}
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if _, hide := hidden[realmAliasPrefix+":"+name]; hide {
			continue
		}
		// 两域都被黑名单藏起来时 all: 没有意义（点名调用同样会被拦）。
		_, cnHidden := hidden["cn:"+name]
		_, glHidden := hidden["global:"+name]
		if cnHidden && glHidden {
			continue
		}
		out = append(out, mergeRealmEntries(name, cn[name], gl[name]))
	}
	return out
}

// modelHidden 判定一次请求的模型是否被 models.hidden 拦截。
//
// all: 的判定要多看两眼：它自己可以被单独藏（all:x），两域都被藏时它也没意义。
func modelHidden(hidden map[string]struct{}, realm, bare string, anyRealm bool) bool {
	if len(hidden) == 0 {
		return false
	}
	if _, ok := hidden[realm+":"+bare]; ok {
		return true
	}
	if !anyRealm {
		return false
	}
	if _, ok := hidden[realmAliasPrefix+":"+bare]; ok {
		return true
	}
	_, cnHidden := hidden["cn:"+bare]
	_, glHidden := hidden["global:"+bare]
	return cnHidden && glHidden
}

// samePromo 判定两域条目描述的是同一个限时活动。
func samePromo(cn, gl map[string]any) bool {
	cnLabel, _ := cn["promo_label"].(string)
	glLabel, _ := gl["promo_label"].(string)
	if cnLabel == "" || cnLabel != glLabel {
		return false
	}
	cnActive := truthy(cn["promo_active"])
	glActive := truthy(gl["promo_active"])
	return cnActive == glActive
}

// truthy 把 JSON 反序列化出来的布尔/数字字符串统一成 bool。
func truthy(v any) bool {
	switch x := v.(type) {
	case bool:
		return x
	case float64:
		return x != 0
	case int:
		return x != 0
	case int64:
		return x != 0
	case string:
		return x == "true" || x == "1"
	}
	return false
}

// numberOf 把条目里的数值统一成 float64（JSON 数字是 float64，代码内部写入的
// 可能是 int/int64）。
func numberOf(v any) (float64, bool) {
	switch x := v.(type) {
	case float64:
		return x, true
	case int:
		return float64(x), true
	case int64:
		return float64(x), true
	case int32:
		return float64(x), true
	}
	return 0, false
}

// minNumberField 取两域同名字段里较小的值，并保持原有整数形态（下游按整数读）。
func minNumberField(cn, gl map[string]any, key string) (any, bool) {
	cnV, cnOK := numberOf(cn[key])
	glV, glOK := numberOf(gl[key])
	switch {
	case cnOK && glOK:
		if glV < cnV {
			return gl[key], true
		}
		return cn[key], true
	case cnOK:
		return cn[key], true
	case glOK:
		return gl[key], true
	}
	return nil, false
}

// stringSlice 把 any 转成 []string（条目里写的是 []string，个别路径可能是 []any）。
func stringSlice(v any) []string {
	switch x := v.(type) {
	case []string:
		return x
	case []any:
		out := make([]string, 0, len(x))
		for _, item := range x {
			if s, ok := item.(string); ok {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}

// intersectStrings 返回 a 中同时出现在 b 里的元素（保持 a 的顺序）。
func intersectStrings(a, b []string) []string {
	if len(a) == 0 || len(b) == 0 {
		return nil
	}
	in := make(map[string]bool, len(b))
	for _, s := range b {
		in[s] = true
	}
	out := make([]string, 0, len(a))
	for _, s := range a {
		if in[s] {
			out = append(out, s)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// containsString 判断切片是否含该元素。
func containsString(list []string, s string) bool {
	if s == "" {
		return false
	}
	for _, item := range list {
		if item == s {
			return true
		}
	}
	return false
}
