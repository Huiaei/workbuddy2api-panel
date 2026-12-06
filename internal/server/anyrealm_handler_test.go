// all: 前缀（网关统一决策）的端到端行为：
//   - 决策域由池子按可用号数/余额挑，挑不到就换域；
//   - 显式 cn:/global: 前缀仍被钉死（不被新特性改写）；
//   - global 关闭时 all: 只能落 cn。
package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/linguo2625469/workbuddy2api-panel/internal/pool"
)

func chatWithModel(h *Handler, model string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/chat/completions",
		strings.NewReader(`{"model":"`+model+`","messages":[{"role":"user","content":"hi"}]}`)))
	return rec
}

// cn 域整域不可服务时，all: 必须直接落到 global（而不是先白撞一次 cn）。
func TestAllPrefixRoutesToGlobalWhenCnUnavailable(t *testing.T) {
	calls := map[string]int{}
	up := newFakeUpstream(t, func(authz string) (int, string, bool) {
		calls[authz]++
		return 200, sseOK, true
	})
	p := newRealmPool(t)
	p.Cooldown("cn1", pool.CoolSoft, time.Hour, "test: cn 域冷却")
	h := NewHandler(Config{Pool: p, Upstream: up, GlobalEnabled: true})

	rec := chatWithModel(h, "all:deepseek-v4.1-flash-sg")
	if rec.Code != http.StatusOK {
		t.Fatalf("code=%d body=%s (want 200)", rec.Code, rec.Body)
	}
	if calls["Bearer at-gl"] != 1 || calls["Bearer at-cn"] != 0 {
		t.Errorf("calls=%v want 只打 global 1 次（cn 域无可用号）", calls)
	}
}

// 运维用 pool.prefer_realm 指定偏好域时，两域都健康也听运维的。
func TestAllPrefixHonorsPreferRealm(t *testing.T) {
	calls := map[string]int{}
	up := newFakeUpstream(t, func(authz string) (int, string, bool) {
		calls[authz]++
		return 200, sseOK, true
	})
	p := newRealmPool(t)
	p.SetPreferRealm("global")
	h := NewHandler(Config{Pool: p, Upstream: up, GlobalEnabled: true})

	if rec := chatWithModel(h, "all:deepseek-v4.1-flash-sg"); rec.Code != http.StatusOK {
		t.Fatalf("code=%d body=%s (want 200)", rec.Code, rec.Body)
	}
	if calls["Bearer at-gl"] != 1 || calls["Bearer at-cn"] != 0 {
		t.Errorf("calls=%v want 只打 global（prefer_realm=global）", calls)
	}
}

// 决策域对这个模型 11102 时，all: 必须换到另一域再试——否则 all: 在
// 「模型只在另一域目录里」的场景下就是个死型号（这正是 all: 存在的意义）。
func TestAllPrefixFallsBackOnModelMissing(t *testing.T) {
	calls := map[string]int{}
	up := newFakeUpstream(t, func(authz string) (int, string, bool) {
		calls[authz]++
		if authz == "Bearer at-cn" {
			return 400, `{"code":11102,"msg":"model [deepseek-v4.1-flash-sg] service info not found"}`, false
		}
		return 200, sseOK, true
	})
	p := newRealmPool(t)
	p.SetPreferRealm("cn") // 先定 cn，再由回退救回来
	h := NewHandler(Config{Pool: p, Upstream: up, GlobalEnabled: true})

	rec := chatWithModel(h, "all:deepseek-v4.1-flash-sg")
	if rec.Code != http.StatusOK {
		t.Fatalf("code=%d body=%s (want 200: all: 在 11102 后必须换域)", rec.Code, rec.Body)
	}
	if calls["Bearer at-cn"] != 1 || calls["Bearer at-gl"] != 1 {
		t.Errorf("calls=%v want cn 1 次（11102）→ global 1 次（回退成功）", calls)
	}
}

// 显式 cn: 前缀不受新特性影响：即便 global 更空闲，也只打 cn。
func TestExplicitRealmStaysPinnedWithAllFeature(t *testing.T) {
	calls := map[string]int{}
	up := newFakeUpstream(t, func(authz string) (int, string, bool) {
		calls[authz]++
		return 200, sseOK, true
	})
	p := newRealmPool(t)
	p.SetPreferRealm("global")
	p.SetCrossDomainFallback(true)
	h := NewHandler(Config{Pool: p, Upstream: up, GlobalEnabled: true})

	if rec := chatWithModel(h, "cn:deepseek-v4.1-flash-sg"); rec.Code != http.StatusOK {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body)
	}
	if calls["Bearer at-cn"] != 1 || calls["Bearer at-gl"] != 0 {
		t.Errorf("calls=%v want 只打 cn（显式前缀钉死）", calls)
	}
}

// GlobalEnabled=false（逃生门关闭）时 all: 只能落 cn——不能因为池里有 global 号就绕开开关。
func TestAllPrefixStaysCnWhenGlobalDisabled(t *testing.T) {
	calls := map[string]int{}
	up := newFakeUpstream(t, func(authz string) (int, string, bool) {
		calls[authz]++
		return 200, sseOK, true
	})
	p := newRealmPool(t)
	h := NewHandler(Config{Pool: p, Upstream: up}) // GlobalEnabled 缺省 false

	if rec := chatWithModel(h, "all:deepseek-v4.1-flash-sg"); rec.Code != http.StatusOK {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body)
	}
	if calls["Bearer at-cn"] != 1 || calls["Bearer at-gl"] != 0 {
		t.Errorf("calls=%v want 只打 cn（global 已关闭）", calls)
	}
}
