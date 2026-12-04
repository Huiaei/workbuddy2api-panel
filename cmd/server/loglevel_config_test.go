package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/linguo2625469/workbuddy2api-panel/internal/loglevel"
)

// logging.log_file_level：缺省 info（与历史行为一致），拼错的级别名要在启动期
// 就报错——否则用户写了 "waring" 会静默按 info 全量落盘，以为筛过了。
func TestLogFileLevelDefaultsAndValidation(t *testing.T) {
	dir := t.TempDir()

	fp := filepath.Join(dir, "default.json")
	if err := os.WriteFile(fp, []byte(`{"listen":":7863"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := Load(fp)
	if err != nil {
		t.Fatalf("缺省配置应能加载: %v", err)
	}
	if c.Logging.LogFileLevel != "info" {
		t.Fatalf("缺省 log_file_level=%q，要求 info", c.Logging.LogFileLevel)
	}

	ok := filepath.Join(dir, "ok.json")
	os.WriteFile(ok, []byte(`{"logging":{"log_file_level":"warn"}}`), 0o600)
	if c, err = Load(ok); err != nil || c.Logging.LogFileLevel != "warn" {
		t.Fatalf("显式 warn 应被接受，得到 %q / %v", c.Logging.LogFileLevel, err)
	}

	// 空串按 info 归一（用户手改 JSON 删掉值时不该报错）。
	blank := filepath.Join(dir, "blank.json")
	os.WriteFile(blank, []byte(`{"logging":{"log_file_level":"  "}}`), 0o600)
	if c, err = Load(blank); err != nil || c.Logging.LogFileLevel != "info" {
		t.Fatalf("空值应归一为 info，得到 %q / %v", c.Logging.LogFileLevel, err)
	}

	bad := filepath.Join(dir, "bad.json")
	os.WriteFile(bad, []byte(`{"logging":{"log_file_level":"waring"}}`), 0o600)
	if _, err := Load(bad); err == nil {
		t.Fatal("拼错的级别必须报错，不能静默按 info 处理")
	}
}

// 环境变量优先于文件，且要让面板知道这个字段已被 env 接管（否则面板显示
// 「已保存」但其实不生效）。
func TestLogFileLevelEnvOverride(t *testing.T) {
	t.Setenv("WB2A_LOG_FILE_LEVEL", "error")
	dir := t.TempDir()
	fp := filepath.Join(dir, "c.json")
	os.WriteFile(fp, []byte(`{"logging":{"log_file_level":"warn"}}`), 0o600)
	c, err := Load(fp)
	if err != nil {
		t.Fatal(err)
	}
	if c.Logging.LogFileLevel != "error" {
		t.Fatalf("env 应覆盖文件，得到 %q", c.Logging.LogFileLevel)
	}
	managed := c.EnvironmentManagedFields()
	found := false
	for _, f := range managed {
		if f == "logging.log_file_level" {
			found = true
		}
	}
	if !found {
		t.Fatalf("EnvironmentManagedFields 里缺 logging.log_file_level：%v", managed)
	}
}

// 文件 sink 的级别过滤必须真的生效，且只影响文件——面板环形缓冲仍收全量。
func TestLogFileSinkFiltersByLevel(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "wb2api.log")
	s := newLogSinks()
	defer s.Close()
	if err := s.attachFile(path, 1, 1, int(loglevel.Warn), "warn"); err != nil {
		t.Fatalf("attachFile: %v", err)
	}
	lines := "INFO: 不该落盘\nWARN: [pool] 该落盘\npanel: 统计行也不该落盘\nERR: 崩溃该落盘\n"
	if _, err := s.system.Write([]byte(lines)); err != nil {
		t.Fatalf("sink 写入报错: %v", err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读日志文件: %v", err)
	}
	got := string(raw)
	for _, want := range []string{"WARN: [pool] 该落盘", "ERR: 崩溃该落盘"} {
		if !strings.Contains(got, want) {
			t.Fatalf("文件里缺 %q；实际内容：%q", want, got)
		}
	}
	for _, bad := range []string{"INFO:", "panel: 统计行"} {
		if strings.Contains(got, bad) {
			t.Fatalf("低级别行不该落盘，却出现 %q；实际内容：%q", bad, got)
		}
	}
}
