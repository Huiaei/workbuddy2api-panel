// Package loglevel 给网关日志加「最小级别」这一层：落盘文件可以只收警告以上，
// 而控制台与面板环形缓冲仍然全量——两者互不影响。
//
// 为什么不用成熟的日志库（zap/logrus/slog）：本项目的日志入口是标准库 log 包，
// 全仓 300+ 处 log.Printf 已经形成固定文案习惯（见 logfmt 包注释：正常流转不打
// 级别字样，可疑/降级/失败行加 WARN:/ERR: 前缀）。换成结构化日志要改掉每一条
// 调用点，收益只是「级别字段更干净」，代价是巨大的 diff 和一次高风险的回归面。
// 这里改成**按既有文案前缀识别级别**：不动任何调用点，只多一层过滤器。
//
// 语义约定（与 logfmt 包注释一致，新增调用点请遵守）：
//   - "WARN: …" / "警告 …"        → Warn
//   - "ERR: …" / "ERROR: …"       → Error
//   - "INFO: …"                   → Info（显式标注）
//   - "DEBUG: …" / "TRACE: …"     → Debug
//   - 其它（含 "panel: …" 等模块前缀）→ Info
//
// 已知取舍：按前缀识别意味着「行内出现『失败』但前缀是 panel:」的统计行仍算
// Info——这是故意的。若按关键词判级，像「panel: 任务 … 失败 0 项」这种正常
// 汇总行会被误报成错误，反而让 level=error 的文件里塞满噪音。
package loglevel

import (
	"io"
	"regexp"
	"strings"
	"sync"
)

// Level 日志级别（数值越大越严重，便于直接比较）。
type Level int

const (
	// Debug 只在显式标注 DEBUG:/TRACE: 时出现。
	Debug Level = 10
	// Info 正常流转（默认级别，绝大多数日志行）。
	Info Level = 20
	// Warn 可疑、降级、可恢复失败。
	Warn Level = 30
	// Error 失败、上游拒绝、不可恢复错误。
	Error Level = 40
)

// String 返回配置里使用的名字。
func (l Level) String() string {
	switch l {
	case Debug:
		return "debug"
	case Warn:
		return "warn"
	case Error:
		return "error"
	default:
		return "info"
	}
}

// Parse 解析配置值（大小写不敏感）。第二个返回值表示是否识别。
//
// 接受 debug/info/warn/warning/error/err 六种写法；"all" 与 "trace" 归到 debug
// （"all" 表示不筛，等价于从最细的开始记）。
func Parse(s string) (Level, bool) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "debug", "trace", "all":
		return Debug, true
	case "info", "":
		return Info, true
	case "warn", "warning":
		return Warn, true
	case "error", "err", "fatal":
		return Error, true
	}
	return Info, false
}

// tsPrefixRe 标准库 log 包默认 flags 产生的行首时间戳（ring.go 里也有一份，
// 那是入环前剥离用的；这里只用于跳过它再判级别）。
var tsPrefixRe = regexp.MustCompile(`^\d{4}/\d{2}/\d{2} \d{2}:\d{2}:\d{2}(\.\d+)? `)

// modPrefixRe 行首方括号模块前缀（"panel: " 之类不在其中——那是有语义的文案）。
var modPrefixRe = regexp.MustCompile(`^\[[^\]]{1,24}\]\s*`)

// Detect 按文案前缀判断一条日志行的级别。
func Detect(line string) Level {
	s := tsPrefixRe.ReplaceAllString(line, "")
	s = strings.TrimLeft(s, " \t")
	// 跳过最多两层 [mod] 前缀（"[pool] [sched] WARN: …" 这种分层写法）。
	for i := 0; i < 2; i++ {
		if !modPrefixRe.MatchString(s) {
			break
		}
		s = strings.TrimLeft(modPrefixRe.ReplaceAllString(s, ""), " \t")
	}
	head := s
	if i := strings.IndexAny(head, ": \t"); i >= 0 {
		head = head[:i]
	}
	switch strings.ToUpper(strings.TrimSpace(head)) {
	case "ERR", "ERROR", "FATAL", "PANIC":
		return Error
	case "WARN", "WARNING":
		return Warn
	case "DEBUG", "TRACE":
		return Debug
	case "INFO":
		return Info
	}
	// 中文前缀（少数调用点直接写「警告」）。
	if strings.HasPrefix(s, "警告") {
		return Warn
	}
	if strings.HasPrefix(s, "错误") {
		return Error
	}
	// 无前缀但含 panic/fatal 的崩溃行（runtime 与 log.Fatalf 的输出形态）。
	lower := strings.ToLower(s)
	if strings.HasPrefix(lower, "panic:") || strings.Contains(lower, " fatal: ") {
		return Error
	}
	return Info
}

// Enabled 报告某级别是否应写入（min 及更严重的级别写入）。
func Enabled(l, min Level) bool { return l >= min }

// Writer 按最小级别过滤后再转交给下游（并发安全，实现 io.Writer）。
//
// 为什么在 Writer 里按行过滤而不是在调用点分支：log 包的每条输出都以 \n 结尾，
// 但一次 Write 可能携带多行（例如 fmt.Fprintln 拼接的块）。这里保留半行缓冲，
// 保证跨 Write 的长行不会被拆成两次判断。
type Writer struct {
	dst io.Writer
	min Level

	mu   sync.Mutex
	rest []byte
}

// NewWriter 把 dst 包一层级别过滤。dst 为 nil 时丢弃所有输出。
func NewWriter(dst io.Writer, min Level) *Writer {
	return &Writer{dst: dst, min: min}
}

// Min 返回当前最小级别。
func (w *Writer) Min() Level { return w.min }

// Write 逐行判断：达标转交，不达标丢弃。
//
// 返回值恒为 len(p) 且 err 为 nil（除非下游真的写失败）：日志等级不该因为
// 「这一行被过滤掉」而让 io.MultiWriter 认为整条链路出错——MultiWriter 遇错
// 会提前中断，后面的 sink（面板环形缓冲）就收不到内容了。
func (w *Writer) Write(p []byte) (int, error) {
	if w == nil || w.dst == nil {
		return len(p), nil
	}
	// 不筛的时候直通：保留「一次 Write 原样转发」的既有语义（默认配置下这条
	// 路径是零成本的，行为与没有这一层完全一致）。
	if w.min <= Info {
		return w.dst.Write(p)
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	buf := p
	if len(w.rest) > 0 {
		buf = append(append([]byte{}, w.rest...), p...)
		w.rest = nil
	}
	for {
		i := indexByte(buf, '\n')
		if i < 0 {
			// 半行：留到下次 Write 一起判断（避免把一条长日志劈成两段）。
			if len(buf) > 0 {
				w.rest = append(w.rest[:0], buf...)
			}
			return len(p), nil
		}
		line := buf[:i+1]
		buf = buf[i+1:]
		if w.min <= Info || Enabled(Detect(string(line)), w.min) {
			if _, err := w.dst.Write(line); err != nil {
				return len(p), nil
			}
		}
		if len(buf) == 0 {
			return len(p), nil
		}
	}
}

func indexByte(b []byte, c byte) int {
	for i := 0; i < len(b); i++ {
		if b[i] == c {
			return i
		}
	}
	return -1
}
