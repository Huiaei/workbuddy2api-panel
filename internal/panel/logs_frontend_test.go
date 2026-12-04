package panel

import (
	"os"
	"os/exec"
	"strings"
	"testing"
)

// 运行日志的级别筛选与行色标：查询串由 logLevelQuery 生成（服务端筛），
// 着色由 logEntryClass 决定（后端 lvl 优先，缺字段才回落到关键词）。
func TestAppJSLogLevelHelpers(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed; log level frontend test skipped")
	}
	script := `const fs = require('fs');
const vm = require('vm');
const src = fs.readFileSync(process.argv[2], 'utf8');
const start = src.indexOf('function logLevelQuery(');
const end = src.indexOf('async function loadLogs(');
if (start < 0 || end < 0 || end <= start) throw new Error('log level helpers not found');
const ctx = {};
vm.createContext(ctx);
vm.runInContext("'use strict';\n" + src.slice(start, end) +
  '\nthis.logLevelQuery=logLevelQuery; this.logEntryClass=logEntryClass;', ctx);
process.stdout.write(JSON.stringify({
  q_all: ctx.logLevelQuery('all'),
  q_empty: ctx.logLevelQuery(''),
  q_warn: ctx.logLevelQuery('warn'),
  q_error: ctx.logLevelQuery('error'),
  q_undefined: ctx.logLevelQuery(undefined),
  c_error: ctx.logEntryClass({ lvl: 'error', text: '随便什么' }),
  c_warn: ctx.logEntryClass({ lvl: 'warn', text: '随便什么' }),
  c_info: ctx.logEntryClass({ lvl: 'info', text: 'WARN: 文案里有警告但级别是 info' }),
  c_debug: ctx.logEntryClass({ lvl: 'debug', text: '' }),
  c_legacy_err: ctx.logEntryClass({ text: 'ERR: 旧数据没有 lvl' }),
  c_legacy_ok: ctx.logEntryClass({ text: 'panel: 任务全部完成' }),
  c_nil: ctx.logEntryClass(null),
}));`
	f, err := os.CreateTemp(t.TempDir(), "log-level-*.cjs")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(script); err != nil {
		t.Fatal(err)
	}
	f.Close()
	out, err := exec.Command(node, f.Name(), "app.js").CombinedOutput()
	if err != nil {
		t.Fatalf("log level node test failed: %v\n%s", err, out)
	}
	// q_* 钉住「all/空 → 不带参数（后端全量）」；c_* 钉住「后端级别优先」——
	// 尤其 c_info：文案里出现 WARN 也必须不着色，否则等于又回到关键词猜测。
	const want = `{"q_all":"logs","q_empty":"logs","q_warn":"logs?level=warn","q_error":"logs?level=error","q_undefined":"logs","c_error":" e","c_warn":" w","c_info":"","c_debug":"","c_legacy_err":" e","c_legacy_ok":"","c_nil":""}`
	if strings.TrimSpace(string(out)) != want {
		t.Fatalf("log level helpers=%s want %s", out, want)
	}
}
