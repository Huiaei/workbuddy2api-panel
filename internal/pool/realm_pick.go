// "all:" 前缀的跨域分流决策：由网关在两个上游域之间挑一个。
//
// 为什么要有这一层：cn 与 global 各有独立账号池，同一个模型 id 两边都可能存在。
// 以前的做法是把两边都列给下游（cn:x / global:x），由用户自己选——用户既不知道
// 哪边今天还有号，也不知道哪边余额更充裕，选错就是一次 503/11102。
// all:x 把这件判定收回到网关：按「此刻能服务该模型的账号数」优先、其次「可动用
// 余额」、最后在两域打平时轮流，选出一个具体域交给后面的选号/计费/日志。
//
// 边界：只影响 all: 的初始域。cn:/global: 前缀与裸名的语义一字不改。
package pool

import (
	"sync/atomic"
	"time"
)

// realmPickSeq 仅在两域负载完全打平时用作轮转序号，避免 all: 恒选同一域。
// 进程级（不是按模型），足够抵消「两边一样健康」时的系统性偏斜。
var realmPickSeq uint32

// SetPreferRealm 设置 "all:" 的偏好域（"" = 自动；"cn"/"global" = 优先该域）。
//
// 偏好只在「该域此刻真能服务这个模型」时生效：运维手选 global 但 global 的号全在
// 冷却里时，仍然会落到 cn——把死域选出来只是把 503 提前。
func (p *Pool) SetPreferRealm(realm string) {
	p.mu.Lock()
	p.preferRealm = realm
	p.mu.Unlock()
}

// PreferRealm 返回当前 "all:" 偏好域（"" = 自动）。
func (p *Pool) PreferRealm() string {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.preferRealm
}

// RealmLoad 返回 realm 内此刻能服务该模型的账号数，以及这些账号的可动用余额合计。
//
// 判定口径与 pick 的候选一致（模型级 6004/11102 冷却豁免、在途满、积分保底、燃尽
// 熔断都计入），只是只读不改状态；realm="" 时统计全池。
func (p *Pool) RealmLoad(model, realm string) (servable int, credits int64) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	now := time.Now()
	for _, e := range p.byUID {
		if realm != "" && e.a.Realm() != realm {
			continue
		}
		if !e.healthyForModel(now, model) {
			continue
		}
		if p.burnBlocked(e, now) {
			continue
		}
		if p.inFlightFull(e) {
			continue
		}
		if p.floorBlockedForRealmModel(e, model, realm, now) {
			continue
		}
		servable++
		credits += e.credits
	}
	return servable, credits
}

// PickRealmForModel 为 "all:" 前缀挑一个上游域（"cn" / "global"）。
//
// 排序依据依次是：
//  1. 运维偏好域（prefer_realm）——只要它此刻能服务这个模型；
//  2. 能服务该模型的账号数多的一侧（容量大的一侧更能吸收突发）；
//  3. 可动用余额合计多的一侧（同样有号时，别把余额紧的一侧先烧干）；
//  4. 两域打平 → 轮流（realmPickSeq）。
//
// 两域都不可服务时返回 "cn"：让既有的「全池无可用号」路径（503 no_healthy_account）
// 照常工作，而不是造一个新的错误语义。
func (p *Pool) PickRealmForModel(model string, globalEnabled bool) string {
	if !globalEnabled {
		return "cn"
	}
	cnN, cnC := p.RealmLoad(model, "cn")
	glN, glC := p.RealmLoad(model, "global")

	if pr := p.PreferRealm(); pr != "" {
		switch pr {
		case "global":
			if glN > 0 {
				return "global"
			}
		case "cn":
			if cnN > 0 {
				return "cn"
			}
		}
	}
	switch {
	case cnN == 0 && glN == 0:
		return "cn"
	case cnN == 0:
		return "global"
	case glN == 0:
		return "cn"
	case cnN != glN:
		if glN > cnN {
			return "global"
		}
		return "cn"
	case cnC != glC:
		if glC > cnC {
			return "global"
		}
		return "cn"
	}
	if atomic.AddUint32(&realmPickSeq, 1)%2 == 0 {
		return "cn"
	}
	return "global"
}
