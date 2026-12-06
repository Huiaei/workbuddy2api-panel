package server

import "strings"

// realmAliasPrefix 是「两域都有同名模型时由网关统一决策」的模型前缀。
//
// 语义（2026-12-06 引入）：
//
//	all:model  → 网关自己挑 cn:model 还是 global:model（按两域此刻能服务的账号数
//	             与可动用余额），之后一路当作具体域处理：选号、粘性、计费、
//	             日志、模型级负缓存全部用挑出来的那个域。
//	cn:model   → 只打 cn（行为与引入前完全一致）。
//	global:model → 只打 global。
//	裸 model   → 仍是 cn（现状零回归）。
//
// 前缀是网关侧的路由协议，出站请求一律只带裸模型名。
const realmAliasPrefix = "all"

// resolveModelDetailAll 在 resolveModelDetail 之上识别 "all:" 前缀。
//
// 返回值：
//
//	realm        解析出的域；"all:" 时为 ""（尚未决定），裸名时为 "cn"。
//	bare         出站/选号/账本使用的裸模型名。
//	realmExplicit 调用方是否显式写了域前缀（cn/global/all 都算显式）。
//	anyRealm     是否写了 "all:"（由网关统一决策）。
//
// 与 resolveModelDetail 的差别只有 "all:"：它必须让调用方知道「域还没定」，
// 否则裸名的默认 cn 会被当成用户的选择，all: 就退化成了 cn:。
func resolveModelDetailAll(model string) (realm, bare string, realmExplicit, anyRealm bool) {
	idx := strings.IndexByte(model, ':')
	if idx < 0 {
		return "cn", model, false, false
	}
	switch model[:idx] {
	case "cn", "global":
		return model[:idx], model[idx+1:], true, false
	case realmAliasPrefix:
		return "", model[idx+1:], true, true
	}
	return "cn", model, false, false
}

// resolveModelDetail 解析模型名协议（PLAN D6），并区分「realm 是否由调用方显式写出」：
//
//	分布式前缀： "[realm:]model"
//
// 取第一个 ":"，前段恰为 "cn"/"global" 才剥离；否则视为裸名，realm=cn、bare=原串。
// 大小写敏感（前缀必须是精确的小写枚举）。bare 即出站/选号/账本使用的裸模型名。
//
// 第三个返回值 realmExplicit 供跨域回退（issue #135）判定：只有裸名（false）才允许
// 在首选域选不到号时改用另一域；显式 cn:/global: 前缀永不被回退改写。
//
// "all:" 在这个两返回值形态里表现为 realm=""（域待定），完整语义见 resolveModelDetailAll。
func resolveModelDetail(model string) (realm, bare string, realmExplicit bool) {
	realm, bare, realmExplicit, _ = resolveModelDetailAll(model)
	return realm, bare, realmExplicit
}

// resolveModel 是 resolveModelDetail 的两返回值形态（既有调用方语义零改动）。
func resolveModel(model string) (realm, bare string) {
	realm, bare, _ = resolveModelDetail(model)
	return realm, bare
}

// ResolveModel 是 resolveModel 的导出面（跨包调用）。
func ResolveModel(model string) (realm, bare string) { return resolveModel(model) }

// otherRealm 返回另一个选号域（"cn" ↔ "global"），供跨域回退使用。
func otherRealm(realm string) string {
	if realm == "global" {
		return "cn"
	}
	return "global"
}
