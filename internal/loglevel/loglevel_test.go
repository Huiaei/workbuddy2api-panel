package loglevel

import (
	"bytes"
	"strings"
	"testing"
)

func TestDetectLevels(t *testing.T) {
	cases := []struct {
		line string
		want Level
	}{
		// 既有文案约定：行首 WARN:/ERR: 前缀（logfmt 包注释里的口径）。
		{"WARN: [pool] uid=1234 冷却 30s", Warn},
		{"WARNING: something odd", Warn},
		{"ERR: upstream 400", Error},
		{"ERROR: boom", Error},
		{"FATAL: cannot bind", Error},
		{"PANIC: nil map", Error},
		{"INFO: 启动完成", Info},
		{"DEBUG: detail", Debug},
		{"TRACE: detail", Debug},
		// 标准库 log 包的行首时间戳要被跳过。
		{"2026/12/04 10:11:12 WARN: 时间戳在前面", Warn},
		{"2026/12/04 10:11:12.123 ERR: 带毫秒", Error},
		// 方括号模块前缀要被跳过（最多两层）。
		{"[pool] WARN: 模块前缀", Warn},
		{"[pool] [sched] ERR: 两层前缀", Error},
		// 无级别字样的正常流转 = Info；「panel:」是有语义的文案前缀，不能当模块前缀吞掉。
		{"panel: 任务 3 项：成功 2 项，失败 1 项", Info},
		{"checkin uid=abcd1234: 已签到", Info},
		{"| #1 | 200 | cn:deepseek | 12 tok |", Info},
		{"", Info},
		// 中文前缀。
		{"警告：上游返回空 choices", Warn},
		{"错误：解析失败", Error},
		// 崩溃形态（无级别字样但确实是 Error）。
		{"panic: runtime error: index out of range", Error},
		{"http: server closed fatal: true", Error},
		// 陷阱：关键词出现在行内但前缀是普通文案，不能被误判成错误/警告——
		// 否则 level=error 的文件会被正常汇总行灌满。
		{"panel: 一键完成 5 项，失败 0 项", Info},
		{"balance uid=abcd1234: 剩余 1234（其中 30 天后到期 100）", Info},
		{"travel uid=abcd1234: 冷却结束，恢复派发", Info},
	}
	for _, c := range cases {
		if got := Detect(c.line); got != c.want {
			t.Errorf("Detect(%q) = %v, want %v", c.line, got, c.want)
		}
	}
}

func TestParseLevelNames(t *testing.T) {
	ok := map[string]Level{
		"debug": Debug, "DEBUG": Debug, "trace": Debug, "all": Debug,
		"info": Info, " Info ": Info, "": Info,
		"warn": Warn, "WARNING": Warn,
		"error": Error, "err": Error, "fatal": Error,
	}
	for in, want := range ok {
		got, valid := Parse(in)
		if !valid || got != want {
			t.Errorf("Parse(%q) = (%v,%v), want (%v,true)", in, got, valid, want)
		}
	}
	for _, bad := range []string{"verbose", "notice", "2"} {
		if _, valid := Parse(bad); valid {
			t.Errorf("Parse(%q) 应为未识别", bad)
		}
	}
}

func TestWriterFiltersByLevel(t *testing.T) {
	var buf bytes.Buffer
	w := NewWriter(&buf, Warn)
	payload := strings.Join([]string{
		"INFO: 正常流转",
		"WARN: 可疑",
		"panel: 统计行",
		"ERR: 失败",
	}, "\n") + "\n"
	n, err := w.Write([]byte(payload))
	if err != nil || n != len(payload) {
		t.Fatalf("Write 返回 (%d,%v)，要求 (%d,nil)", n, err, len(payload))
	}
	out := buf.String()
	if strings.Contains(out, "INFO:") || strings.Contains(out, "panel:") {
		t.Fatalf("低级别行不该落盘，实际输出：%q", out)
	}
	if !strings.Contains(out, "WARN: 可疑") || !strings.Contains(out, "ERR: 失败") {
		t.Fatalf("高级别行必须落盘，实际输出：%q", out)
	}
}

func TestWriterAndBelowWarnKeepsEverything(t *testing.T) {
	for _, min := range []Level{Debug, Info} {
		var buf bytes.Buffer
		w := NewWriter(&buf, min)
		w.Write([]byte("INFO: a\nWARN: b\nERR: c\ndebug: d\n"))
		if got := strings.Count(buf.String(), "\n"); got != 4 {
			t.Fatalf("min=%v 应全量透传 4 行，实际 %d 行：%q", min, got, buf.String())
		}
	}
}

// 半行必须留到下一行结束再判级：否则一条拼在两段 Write 里的 WARN 会先按
// 前半段的「不像 WARN」被丢掉。
func TestWriterBuffersPartialLine(t *testing.T) {
	var buf bytes.Buffer
	w := NewWriter(&buf, Warn)
	if _, err := w.Write([]byte("WARN: 前半")); err != nil {
		t.Fatalf("第一次 Write 报错: %v", err)
	}
	if buf.Len() != 0 {
		t.Fatalf("没有换行时不该写出任何内容，实际 %q", buf.String())
	}
	if _, err := w.Write([]byte("段\n")); err != nil {
		t.Fatalf("第二次 Write 报错: %v", err)
	}
	if got := buf.String(); got != "WARN: 前半段\n" {
		t.Fatalf("半行拼接结果 = %q", got)
	}
}

func TestWriterNilDestDropsSilently(t *testing.T) {
	var w *Writer
	const line = "ERR: x\n"
	if n, err := w.Write([]byte(line)); err != nil || n != len(line) {
		t.Fatalf("nil Writer 应静默吞掉，得到 (%d,%v)", n, err)
	}
}
