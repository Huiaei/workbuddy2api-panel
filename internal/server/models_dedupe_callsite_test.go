package server

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/linguo2625469/workbuddy2api-panel/internal/auth"
	"github.com/linguo2625469/workbuddy2api-panel/internal/upstream"
)

// 这条护的是**调用点**：disambiguatePromoNames 必须在 modelList 组装完成后真的被调用。
// 只测函数本身的用例（model_name_dedupe_test.go）删掉调用点也不会红。
func TestModelListDedupesPromoNames(t *testing.T) {
	dynamicModelsCache.Lock()
	dynamicModelsCache.ids = []upstream.ModelInfo{
		{ID: "hy4flash-free", Name: "Hy4 flash", PromoLabel: "限时免费", PromoFactor: func() *float64 { v := 0.0; return &v }()},
		{ID: "hy4flash", Name: "Hy4 flash", Credits: "0.03x"},
	}
	dynamicModelsCache.fetched = time.Now()
	dynamicModelsCache.lastFail = time.Time{}
	dynamicModelsCache.Unlock()
	t.Cleanup(func() {
		dynamicModelsCache.Lock()
		dynamicModelsCache.ids = nil
		dynamicModelsCache.fetched = time.Time{}
		dynamicModelsCache.Unlock()
	})

	p := testPoolWith(&auth.Auth{UID: "u1", AccessToken: "at1", ExpiresAt: 9999999999})
	h := NewHandler(Config{Pool: p, Upstream: &upstream.Client{}})

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/v1/models", nil))
	if rec.Code != 200 {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body.String())
	}
	var payload struct {
		Data []map[string]any `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("解析 /v1/models 失败: %v", err)
	}
	names := map[string]string{}
	for _, e := range payload.Data {
		id, _ := e["id"].(string)
		name, _ := e["name"].(string)
		names[id] = name
	}
	if got := names["cn:hy4flash-free"]; !strings.Contains(got, "限时免费") {
		t.Fatalf("免费版 name 应带标签（modelList 没调用 disambiguatePromoNames？），got %q", got)
	}
	if got := names["cn:hy4flash"]; got != "Hy4 flash" {
		t.Fatalf("付费版不该被改名，got %q", got)
	}
}
