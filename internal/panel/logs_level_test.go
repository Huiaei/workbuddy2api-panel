package panel

import (
	"encoding/json"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/linguo2625469/workbuddy2api-panel/internal/loglevel"
)

// 入环时就要把级别记下来：面板「运行日志」的级别筛选与行色标都读这个字段，
// 之前是前端用正则猜文案（「失败 0 项」这种正常汇总行会被染红）。
func TestRingRecordsLevel(t *testing.T) {
	r := NewRing(10)
	lines := "INFO: 正常流转\nWARN: [pool] 冷却 30s\nERR: 上游 400\npanel: 任务 3 项：成功 3 项，失败 0 项\n"
	if _, err := r.Write([]byte(lines)); err != nil {
		t.Fatalf("Write 失败: %v", err)
	}
	entries := r.Snapshot()
	if len(entries) != 4 {
		t.Fatalf("条目数=%d，要求 4", len(entries))
	}
	want := []string{"info", "warn", "error", "info"}
	for i, e := range entries {
		if e.Lvl != want[i] {
			t.Errorf("第 %d 行 lvl=%q，要求 %q（text=%q）", i, e.Lvl, want[i], e.Text)
		}
	}
}

func TestRingSnapshotFromFiltersByLevel(t *testing.T) {
	r := NewRing(10)
	r.Write([]byte("INFO: a\nWARN: b\nERR: c\ndebug: d\n"))
	if got := len(r.Snapshot()); got != 4 {
		t.Fatalf("全量快照=%d 行，要求 4", got)
	}
	if got := len(r.SnapshotFrom(loglevel.Info)); got != 3 {
		t.Fatalf("info 及以上的快照=%d 行，要求 3（显式 debug 行被 info 级别筛掉）", got)
	}
	warnOnly := r.SnapshotFrom(loglevel.Warn)
	if len(warnOnly) != 2 {
		t.Fatalf("warn 及以上=%d 行，要求 2（WARN + ERR）", len(warnOnly))
	}
	if warnOnly[0].Lvl != "warn" || warnOnly[1].Lvl != "error" {
		t.Fatalf("顺序/级别不对: %+v", warnOnly)
	}
	errOnly := r.SnapshotFrom(loglevel.Error)
	if len(errOnly) != 1 || errOnly[0].Lvl != "error" {
		t.Fatalf("仅错误=%+v，要求恰好 1 条 error", errOnly)
	}
}

// 面板 API：level 参数服务端筛，缺省全量；未知级别要明确报错而不是静默全量。
func TestLogsHandlerLevelParam(t *testing.T) {
	p := New(Config{})
	p.logs = NewRing(20)
	p.Logs().Write([]byte("INFO: a\nWARN: b\nERR: c\n"))

	cases := []struct {
		query     string
		wantCode  int
		wantRows  int
		wantLevel string
	}{
		{"", 200, 3, "all"},
		{"?level=all", 200, 3, "all"},
		{"?level=warn", 200, 2, "warn"},
		{"?level=WARN", 200, 2, "warn"},
		{"?level=error", 200, 1, "error"},
		{"?level=info", 200, 3, "info"},
		{"?level=noisy", 400, 0, ""},
	}
	for _, c := range cases {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest("GET", "/panel/api/logs"+c.query, nil)
		p.ServeHTTP(rec, req)
		if rec.Code != c.wantCode {
			t.Fatalf("%q 状态码=%d，要求 %d（body=%s）", c.query, rec.Code, c.wantCode, rec.Body.String())
		}
		if c.wantCode != 200 {
			continue
		}
		var payload struct {
			Entries []LogEntry `json:"entries"`
			Level   string     `json:"level"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
			t.Fatalf("%q 解析失败: %v", c.query, err)
		}
		if len(payload.Entries) != c.wantRows {
			t.Fatalf("%q 返回 %d 行，要求 %d", c.query, len(payload.Entries), c.wantRows)
		}
		if payload.Level != c.wantLevel {
			t.Fatalf("%q level 字段=%q，要求 %q", c.query, payload.Level, c.wantLevel)
		}
	}
}

// 归档恢复的旧条目没有 lvl 字段（JSON 里是空串），级别筛选不能把它们当成
// 错误级别丢掉——它们本应被当作 info 留在结果里。
func TestSnapshotFromTreatsMissingLevelAsInfo(t *testing.T) {
	r := NewRing(5)
	r.mu.Lock()
	r.entries = []LogEntry{{TS: time.Now(), Ch: ChSys, Text: "旧条目"}}
	r.mu.Unlock()
	if got := r.SnapshotFrom(loglevel.Warn); len(got) != 0 {
		t.Fatalf("warn 及以上不该包含无级别的旧条目，得到 %+v", got)
	}
	if got := r.SnapshotFrom(loglevel.Info); len(got) != 1 {
		t.Fatalf("info 及以上应包含无级别的旧条目，得到 %d 条", len(got))
	}
}
