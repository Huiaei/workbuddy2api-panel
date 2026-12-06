package pool

import (
	"testing"
	"time"
)

// "all:" 前缀的分流决策：两域同等健康时轮流；一侧不可服务时必然落到另一侧；
// 运维偏好域优先（但该域没号时不硬选）；号数打平时用余额做次级判据。
func TestPickRealmForModelAlternatesWhenBalanced(t *testing.T) {
	p := realmPool(t)
	a := p.PickRealmForModel("m", true)
	b := p.PickRealmForModel("m", true)
	if a == b {
		t.Fatalf("两域打平时应轮流，连续两次都选了 %q", a)
	}
	for _, r := range []string{a, b} {
		if r != "cn" && r != "global" {
			t.Fatalf("返回值必须是 cn/global，得到 %q", r)
		}
	}
}

func TestPickRealmForModelGlobalDisabled(t *testing.T) {
	p := realmPool(t)
	if got := p.PickRealmForModel("m", false); got != "cn" {
		t.Errorf("GlobalEnabled=false 时 =%q want cn", got)
	}
}

func TestPickRealmForModelPicksOnlyServableSide(t *testing.T) {
	p := realmPool(t)
	p.Cooldown("cn1", CoolSoft, time.Hour, "test")
	p.Cooldown("cn2", CoolSoft, time.Hour, "test")
	if got := p.PickRealmForModel("m", true); got != "global" {
		t.Errorf("cn 全冷却时 =%q want global", got)
	}

	p2 := realmPool(t)
	p2.Cooldown("g1", CoolSoft, time.Hour, "test")
	p2.Cooldown("g2", CoolSoft, time.Hour, "test")
	if got := p2.PickRealmForModel("m", true); got != "cn" {
		t.Errorf("global 全冷却时 =%q want cn", got)
	}

	// 两域都没有号可用：回 cn，让既有的 503 no_healthy_account 路径照常工作。
	p3 := realmPool(t)
	for _, uid := range []string{"cn1", "cn2", "g1", "g2"} {
		p3.Cooldown(uid, CoolSoft, time.Hour, "test")
	}
	if got := p3.PickRealmForModel("m", true); got != "cn" {
		t.Errorf("两域都无号 =%q want cn（交给既有 503 语义）", got)
	}
}

func TestPickRealmForModelHonorsPreferRealm(t *testing.T) {
	p := realmPool(t)
	// 余额做成 cn 明显更多：没有偏好时自动决策必选 cn，这样「偏好被忽略」会立即暴露。
	p.SetCredits("cn1", 5000, 0)
	p.SetCredits("cn2", 5000, 0)
	p.SetCredits("g1", 10, 0)
	p.SetCredits("g2", 10, 0)
	if got := p.PickRealmForModel("m", true); got != "cn" {
		t.Fatalf("无偏好时（cn 余额更多）=%q want cn", got)
	}
	p.SetPreferRealm("global")
	if got := p.PickRealmForModel("m", true); got != "global" {
		t.Errorf("prefer_realm=global 时 =%q want global", got)
	}
	// 偏好域此刻没号 → 仍然落到能服务的一侧（不能把死域硬选出来）。
	p.Cooldown("g1", CoolSoft, time.Hour, "test")
	p.Cooldown("g2", CoolSoft, time.Hour, "test")
	if got := p.PickRealmForModel("m", true); got != "cn" {
		t.Errorf("偏好域无号时 =%q want cn", got)
	}

	p.SetPreferRealm("")
	if got := p.PreferRealm(); got != "" {
		t.Errorf("PreferRealm 复位后 =%q want 空", got)
	}
}

func TestPickRealmForModelTieBreaksOnCredits(t *testing.T) {
	p := realmPool(t)
	// 两域各两个号（号数打平）→ 余额多的一侧胜。
	p.SetCredits("cn1", 5000, 0)
	p.SetCredits("cn2", 5000, 0)
	p.SetCredits("g1", 10, 0)
	p.SetCredits("g2", 10, 0)
	if got := p.PickRealmForModel("m", true); got != "cn" {
		t.Errorf("cn 余额更多时 =%q want cn", got)
	}

	p.SetCredits("g1", 9000, 0)
	p.SetCredits("g2", 9000, 0)
	if got := p.PickRealmForModel("m", true); got != "global" {
		t.Errorf("global 余额更多时 =%q want global", got)
	}
}

func TestRealmLoadCountsAndCredits(t *testing.T) {
	p := realmPool(t)
	p.SetCredits("cn1", 100, 0)
	p.SetCredits("cn2", 200, 0)
	n, c := p.RealmLoad("m", "cn")
	if n != 2 || c != 300 {
		t.Errorf("RealmLoad(cn)=(%d,%d) want (2,300)", n, c)
	}
	if n, c := p.RealmLoad("m", "global"); n != 2 || c != 0 {
		t.Errorf("RealmLoad(global)=(%d,%d) want (2,0)", n, c)
	}
	if n, _ := p.RealmLoad("m", ""); n != 4 {
		t.Errorf("RealmLoad(全池)号数=%d want 4", n)
	}
}
