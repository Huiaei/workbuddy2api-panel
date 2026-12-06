// Package server 暴露 OpenAI 兼容 HTTP 接口，内部驱动 pool 挑号 + upstream 转发。
package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"

	"sync"
	"time"

	"github.com/linguo2625469/workbuddy2api-panel/internal/auth"
	"github.com/linguo2625469/workbuddy2api-panel/internal/guard"
	"github.com/linguo2625469/workbuddy2api-panel/internal/httpauth"
	"github.com/linguo2625469/workbuddy2api-panel/internal/livecfg"
	"github.com/linguo2625469/workbuddy2api-panel/internal/logfmt"
	"github.com/linguo2625469/workbuddy2api-panel/internal/pool"
	"github.com/linguo2625469/workbuddy2api-panel/internal/prompt"
	"github.com/linguo2625469/workbuddy2api-panel/internal/reqlog"
	"github.com/linguo2625469/workbuddy2api-panel/internal/session"
	"github.com/linguo2625469/workbuddy2api-panel/internal/upstream"
	"github.com/linguo2625469/workbuddy2api-panel/internal/usage"
	"math/rand"
)

// Config handler 依赖。
type Config struct {
	Pool      *pool.Pool
	Upstream  *upstream.Client
	APIKey    string // 空 = 不鉴权（静态值；与 Live 同时给出时 Live 优先）
	MaxRotate int    // 单请求最多换号次数，默认 3
	// Session 会话粘性路由器（可选；nil = 关闭粘性，纯 Pick 轮换）。
	Session *session.Router
	// StickyCount 返回当前粘性会话绑定数（供 /status）；nil 时报告 0。
	StickyCount func() int
	// RedisMode 观测字段（"upstash" / "noop"），供 /status 透出。
	RedisMode    string
	SoftCooldown time.Duration // 429/限流文案软冷却基数，默认 600s（连续触发指数退避，封顶 soft_rate_max）
	RefreshSkew  time.Duration // token 提前刷新窗口，默认 10m

	// Panel 管理面板 handler（可选；nil = 不挂载）。挂载在 /panel/ 前缀下，
	// 面板自带 Bearer 鉴权（同一 api_key）与内嵌静态资源，主路由只做转发。
	Panel http.Handler

	// Live 运行期可变配置（面板在线改 api_key / soft_rate / 脱敏开关时立即生效）。
	// nil 时回退静态字段（测试与裸用场景）。
	Live *livecfg.Holder

	// PromptMode "custom"（网关用自有提示词替换 system）/ "passthrough"（透传）。
	PromptMode string
	// PromptText custom 模式下注入的系统提示词文本（来自 config.PromptText）。
	PromptText string

	// GlobalEnabled global realm 路由开关（config global.enabled，缺省 true）。
	// handler 侧第三道闸（与 main 注入 auth 开关、upstream.GlobalEnabled 呼应）：
	// false（显式逃生门）时即便 auth realm=global 也不提供 global: 模型名
	// （modelList 不列 global 名单）。
	GlobalEnabled bool

	// ModelsHidden 模型黑名单原始条目（config models.hidden；Live 为 nil 的
	// 裸用/测试路径经 loadLive() 归一化后使用）。
	ModelsHidden []string

	// Usage 逐请求用量记录器（可选；nil = 不记录）。
	// 在 recordAttempt 这一唯一汇聚点调用，因此流式/非流式、成功/失败都会计入，
	// 且与 pool 的每账号累计器同源，两条口径不会漂移。
	// TrialGuard 试用/限免模型熔断（可选；nil = 关闭）。
	// 观测到监控名单内的模型产生 usage.credit（免费结束开始计费）或到达
	// 限免截止时间时，持久禁用该模型：从 /v1/models 移除，并对该模型的请求
	// 直接返回 403。也支持按时段强制熔断与手动恢复（见 guard 包）。
	TrialGuard *guard.State

	Usage *usage.Recorder

	// RequestLog 请求指标与脱敏 JSONL 归档（可选；nil = 不记录）。
	RequestLog *reqlog.Recorder

	// RecordClientInfo 是否在请求日志里记录调用来源（客户端 IP / User-Agent）。
	// 来自 logging.request_client_info（缺省 true）；关闭时 reqlog 事件的来源字段
	// 保持为空，归档与面板都不出现来源信息。
	RecordClientInfo bool

	// ToolStallRetry 非流式请求命中「声明了 tools 却零 tool_calls 且 stop 收尾」
	// 时的自动重试次数（issue #149）。0 = 不重试（仍记录观测）。
	// 来自 upstream.tool_stall_retry（缺省 1）。**重试不罚账号**（上游行为缺陷，
	// 不是账号问题）——只换号再问一次。
	ToolStallRetry int

	// TTSEnabled / ASREnabled 官方语音端点（/v1/audio/speech、
	// /v1/audio/transcriptions）开关的静态回退（upstream.tts_enabled /
	// upstream.asr_enabled，默认 false）。Live 非 nil 时以热快照为准；裸用/单测
	// 路径用本字段。
	TTSEnabled bool
	ASREnabled bool
	// RestrictionHold 11140 风控连坐的全域派发暂停时长
	// （upstream.restriction_hold_seconds，缺省 1800s；0 = 只保留「命中即停手」
	// 这道闸，不暂停派发）。见 restrict.go。启动时读取。
	RestrictionHold time.Duration

	// RestrictionWaveDiv 连坐阈值的除数（upstream.restriction_wave_div，缺省 10；
	// 0 = 关闭连坐闸，只保留「命中即停手」）。阈值 = 该域可用号数 / div，下限 2。
	// 见 restrict.go。启动时读取。
	RestrictionWaveDiv int
}

// loadLive 返回当前运行期快照；Live 为 nil 时用静态字段合成。
func (h *Handler) loadLive() livecfg.Snapshot {
	if h.cfg.Live != nil {
		return h.cfg.Live.Load()
	}
	return livecfg.Snapshot{
		APIKey:           h.cfg.APIKey,
		SoftCooldown:     h.cfg.SoftCooldown,
		RecordClientInfo: h.cfg.RecordClientInfo,
		HiddenModels:     livecfg.NormalizeHiddenModels(h.cfg.ModelsHidden),
		TTSEnabled:       h.cfg.TTSEnabled,
		ASREnabled:       h.cfg.ASREnabled,
	}
}

// softCooldown 返回当前生效的软冷却基数（热改优先，<=0 回退默认）。
func (h *Handler) softCooldown() time.Duration {
	if d := h.loadLive().SoftCooldown; d > 0 {
		return d
	}
	if h.cfg.SoftCooldown > 0 {
		return h.cfg.SoftCooldown
	}
	return 600 * time.Second
}

// notFoundCooldown 上游 404 的固定短冷却时长。
// 与 SoftCooldown 分流的原因：404 是上游**偶发**路径缺失，不是"本账号在限流"，
// 若共用 soft_rate（600s 起 + 指数升级），一次偶发 404 会把好账号罚 10 分钟并逐次加倍。
// 故固定 60s 防雪崩即可，不随 soft_rate 配置、也不参与软退避指数。
const notFoundCooldown = 60 * time.Second

// ServiceName 网关身份标识。经 /healthz 响应体 service 字段与 X-Service 头同时透出：
// 宿主（如 workbuddy-switch 托管网关子进程）探测同端口的旧服务/其他服务时，对方即使
// 返回 2xx 也不带本标识，宿主据此可识别"假成功"。
const ServiceName = "workbuddy2api"

// Handler 主路由。
type Handler struct {
	cfg     Config
	mux     *http.ServeMux
	degrade degradeGate
	// wafIP WAF IP 级拦截状态机（fail-fast，wafip.go）：短窗多号 WAF 403 →
	// 激活期轮转遇 WAF 403 直接终止（不放大请求量）。进程内状态、重启清零。
	wafIP wafIPGate
	// restrict 11140 连坐闸门（restrict.go）：命中即停手（本请求不换号）+ 同域
	// 短窗被封号数达阈值时暂停该域派发（避免一次请求屠掉整池）。进程内状态、
	// 重启清零。
	restrict restrictionGate
}

// NewHandler 构建 handler。
func NewHandler(cfg Config) *Handler {
	if cfg.MaxRotate <= 0 {
		cfg.MaxRotate = 3
	}
	if cfg.SoftCooldown <= 0 {
		cfg.SoftCooldown = 600 * time.Second // 软限流基数（连续触发按指数退避放大）
	}
	if cfg.RefreshSkew <= 0 {
		cfg.RefreshSkew = 10 * time.Minute
	}
	if cfg.PromptMode == "" {
		cfg.PromptMode = "custom" // 缺省 custom：网关自有提示词
	}
	if cfg.ToolStallRetry < 0 {
		cfg.ToolStallRetry = 0
	}
	h := &Handler{cfg: cfg, mux: http.NewServeMux()}
	h.mux.HandleFunc("POST /v1/chat/completions", h.withAuth(h.chatCompletions))
	// Codex Responses 协议入站（见 responses.go）：与 /v1/chat/completions 共用同一个
	// chatCompletions 内核，只是入站/回程的协议外壳不同。
	h.mux.HandleFunc("POST /v1/responses", h.withAuth(h.responses))
	// Codex 的 WS 升级探测：明确回 426，让客户端立刻粘性回落 HTTPS（不空转重试）。
	h.mux.HandleFunc("GET /v1/responses", h.withAuth(h.responsesWebsocketUnsupported))
	// Anthropic Messages 原生入站（见 messages.go）：官方 SDK 用 x-api-key 而非
	// Bearer，故走 withAnthropicAuth（提升 x-api-key → Bearer 后同一套比较）。
	h.mux.HandleFunc("POST /v1/messages", h.withAnthropicAuth(h.messages))
	h.mux.HandleFunc("POST /messages", h.withAnthropicAuth(h.messages))
	// 联网搜索（Anthropic Messages 兼容形态，见 search_messages.go）。路径刻意不占用
	// /v1/messages——那是 Anthropic 模型对话的标准路径，与上面的原生入站同用。
	h.mux.HandleFunc("POST /v1/search/messages", h.withAuth(h.searchMessages))
	// 官方 agenttool 联网检索透传（见 search.go）：回程原样透出上游 JSON。
	h.mux.HandleFunc("POST /v1/search", h.withAuth(h.search))
	// 官方语音端点（upstream.tts_enabled / asr_enabled，默认关闭；关着时回 403）。
	// 协议来自官方桌面端包的静态反查（见 upstream/speech.go 文件头）。
	h.mux.HandleFunc("POST /v1/audio/speech", h.withAuth(h.speech))
	h.mux.HandleFunc("POST /v1/audio/transcriptions", h.withAuth(h.transcriptions))
	h.mux.HandleFunc("GET /v1/models", h.withAuth(h.models))
	h.mux.HandleFunc("GET /status", h.withAuth(h.status))
	h.mux.HandleFunc("GET /healthz", h.healthz)
	if cfg.Panel != nil {
		h.mux.Handle("/panel/", cfg.Panel) // /panel → /panel/ 由 ServeMux 自动重定向
	}
	return h
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if h.cfg.RequestLog != nil && h.tracedRequest(r) {
		trace := &requestTrace{id: reqlog.NewRequestID(), start: time.Now(), path: r.URL.Path}
		if isSearchPath(r.URL.Path) {
			// 搜索不是模型调用，但面板「模型」列空着无法区分这类流量；
			// 用产品名标注（与 chat 的 model 字段并列展示）。
			trace.model = searchToolLabel
		}
		if isAudioPath(r.URL.Path) {
			// 语音同理：成功路径由 chatStat.model（hunyuan-tts-2.5 / asr）覆盖，
			// 这里只给「没选号就返回」的请求（开关关闭 403、坏 JSON 400）一个可读标识。
			trace.model = audioToolLabel
		}
		if h.loadLive().RecordClientInfo {
			trace.captureClientInfo(r)
		}
		r = r.WithContext(context.WithValue(r.Context(), requestTraceKey{}, trace))
		obs := &responseObserver{ResponseWriter: w}
		w.Header().Set("X-Request-Id", trace.id)
		h.cfg.RequestLog.Begin()
		defer func() {
			status := obs.status
			if status == 0 {
				status = http.StatusOK
			}
			h.cfg.RequestLog.Record(trace.event(status))
		}()
		h.mux.ServeHTTP(obs, r)
		return
	}
	h.mux.ServeHTTP(w, r)
}

// tracedRequest 判断该请求是否需要请求日志记账（指标 + JSONL 归档）。
//
// 搜索与 chat 共用同一份账本：搜索同样消耗账号额度、同样会因上游/账号问题失败，
// 不记账等于在面板「请求记录」里完全看不见搜索流量（此前正是如此——只挂
// /v1/chat/completions 一个硬编码路径）。
//
// 四条入站协议路径一视同仁：/v1/chat/completions、/v1/responses（Codex）、
// /v1/messages（Anthropic 原生）、/v1/search/messages（搜索壳）。
// 此前只挂 chat + 搜索两条，Codex 走 /v1/responses 时整类请求无来源、不入归档
// （请求日志里看不见、面板统计也不计）。
func (h *Handler) tracedRequest(r *http.Request) bool {
	if r.Method != http.MethodPost {
		return false
	}
	return isChatEntry(r.URL.Path) || isSearchPath(r.URL.Path) || isAudioPath(r.URL.Path)
}

// isChatEntry 四条入站协议路径：/v1/responses 与 /v1/messages（含 /messages 别名）
// 经 r.Clone 转进 chatCompletions 内核，与直连的 /v1/chat/completions 共用同一套
// 行日志/归档/来源采集/X-Request-Id——四者一视同仁，别再按单路径放行。
func isChatEntry(path string) bool {
	switch path {
	case "/v1/chat/completions", "/v1/responses", "/v1/messages", "/messages":
		return true
	}
	return false
}

// isSearchPath 判断是否为搜索端点。
//
// 两个：/v1/search/messages（Anthropic 兼容搜索壳）与 /v1/search（官方 agenttool
// 透传）。两者都是真实消耗账号额度的检索流量，都该进请求日志。
func isSearchPath(path string) bool {
	return path == "/v1/search/messages" || path == "/v1/search"
}

func (h *Handler) withAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !httpauth.VerifyBearer(r, h.loadLive().APIKey) {
			writeOpenAIError(w, http.StatusUnauthorized, "invalid_api_key", "missing or invalid API key")
			return
		}
		next(w, r)
	}
}

func (h *Handler) healthz(w http.ResponseWriter, r *http.Request) {
	total, healthy, _, _, _ := h.cfg.Pool.CountsDetailed()
	// 用 ServableNow 判定：healthy>0 但全占满在途时 chat 会 503，探活必须同口径，
	// 否则负载均衡器会把流量持续打进无法受理的实例。
	status := http.StatusOK
	if !h.cfg.Pool.ServableNow() {
		status = http.StatusServiceUnavailable
	}
	// realm_servable 域可服务维度：不改判活语义（存在性探活保持不变），
	// 只新增 CN/global 各自可达性供双域部署运维观察（任一域不可用单独告警）。
	realmServable := map[string]bool{
		"cn":     h.cfg.Pool.ServableForRealm("cn"),
		"global": h.cfg.Pool.ServableForRealm("global"),
	}
	// 恒无鉴权（负载均衡/编排探活只需 2xx/503 语义），身份靠 service 字段 + X-Service 头双保险。
	w.Header().Set("X-Service", ServiceName)
	writeJSON(w, status, map[string]any{
		"healthy":        healthy,
		"total":          total,
		"service":        ServiceName,
		"realm_servable": realmServable,
	})
}

func (h *Handler) status(w http.ResponseWriter, r *http.Request) {
	total, healthy, cooling, disabled, inFlightFull := h.cfg.Pool.CountsDetailed()
	sticky := 0
	if h.cfg.StickyCount != nil {
		sticky = h.cfg.StickyCount()
	}
	redisMode := h.cfg.RedisMode
	if redisMode == "" {
		redisMode = "noop"
	}
	// cost_explore 探索台账（issue #136 §5 可观测性）：累计探索事件数 + 各
	// (域, 模型) 的最近探索时刻（键 "realm|model"）。与 accounts[].model_costs
	// 行对照即可读出「探索→毕业」全链路（单一事实来源，不做双表示）。零回归只增键。
	exploreEvents, exploreLast := h.cfg.Pool.CostExploreStatus()
	writeJSON(w, http.StatusOK, map[string]any{
		"accounts":       h.cfg.Pool.List(),
		"total":          total,
		"healthy":        healthy,
		"cooling":        cooling,
		"disabled":       disabled,
		"in_flight_full": inFlightFull,
		// realm_totals 按域分组的计数汇总（双 realm 并存时运维一眼看到各域可用性）：
		// 只新增字段，既有 total/healthy/cooling/disabled/in_flight_full 汇总键不变（零回归）。
		"realm_totals": map[string]map[string]int{
			"cn":     countsMapFrom(h.cfg.Pool.CountsDetailedForRealm("cn")),
			"global": countsMapFrom(h.cfg.Pool.CountsDetailedForRealm("global")),
		},
		"sticky_sessions": sticky,
		"redis_mode":      redisMode,
		// model_locks 当前有未过期模型级限流的 (域, 模型) 全清单：账号池视图回答
		// 「哪些号不能用」，本键回答「哪些模型不能用、锁了几个号、还要锁多久」。
		// 与 ModelBlocked（请求失败时的单模型判定）互补；无锁时为 null。零回归只增键。
		"model_locks": h.cfg.Pool.ModelLockView(),
		// credit_floor 生效的积分保底值（0 = 关闭）。与 accounts[].credits +
		// model_costs 对照即可判定「某号为何对某模型不出票」。零值也显式写出
		// （运维口径：缺失会让人误以为没记录）。
		"credit_floor": h.cfg.Pool.CreditFloor(),
		// cost_explore 事件与 per-model 时间戳（时间值由 encoding/json 写 RFC3339）。
		"cost_explore": map[string]any{
			"events_total": exploreEvents,
			"per_model":    exploreLast,
		},
	})
}

// countsMapFrom 把 CountsDetailed 五元组打包成 /status 的域分组建模。
func countsMapFrom(total, healthy, cooling, disabled, inFlightFull int) map[string]int {
	return map[string]int{
		"total":          total,
		"healthy":        healthy,
		"cooling":        cooling,
		"disabled":       disabled,
		"in_flight_full": inFlightFull,
	}
}

// dynamicModelsCache 动态模型缓存。
var dynamicModelsCache struct {
	sync.RWMutex
	ids      []upstream.ModelInfo
	fetched  time.Time // 最近一次成功拉取时间
	lastFail time.Time // 最近一次拉取失败时间（负缓存）
}

const (
	// dynamicModelsTTL 模型目录缓存时长。曾是 1h；缩到 10min 对齐「面板实时、
	// API 缓存」的漂移痛点（PR #38 报告）：目录新增模型时面板立即可见，公开
	// /v1/models 最多滞后一个 TTL。再短就不值得——每次失效都是 2 次上游探测。
	dynamicModelsTTL        = 10 * time.Minute
	modelsFetchFailCooldown = 5 * time.Minute
)

// models 返回模型列表：纯动态（缓存 10min），失败/无号返回空列表（无静态兜底——
// 拉不出目录即意味着上游不可用，假名单只会让客户端选到 11102 的模型）。
func (h *Handler) models(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"object": "list",
		"data":   h.modelList(),
	})
}

// fmtCreditsPrefix 从上游 credits 原文提取倍率并格式化为 "[x0.05 credit]"。
// 上游格式不统一："x0.05 credits" / "x0.29" / "x0.00 credits" 等，
// 统一提取 x数字 部分，去 "credits" 后缀。
func fmtCreditsPrefix(raw string) string {
	s := strings.TrimSpace(raw)
	s = strings.TrimSuffix(s, "credits")
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	return "[" + s + " credit]"
}

// effortLevels 把档位列表转成 supported_reasoning_levels 的载荷形态。
//
// 字段名 supported_reasoning_levels 是 magpie / Codex 目录唯一认的档位字段：
// magpie 的 liveModel 读的就是它（magpie-live.go 的 Levels any
// `json:"supported_reasoning_levels"`），levelsOf 接受两种写法——纯字符串
// 数组 ["high"]，或对象数组 [{"effort":"high"}]。这里给对象数组，因为
// Codex 目录本身就是这么写的（{"effort":…}），两种客户端都认。
//
// 载荷形态错一个字节客户端就当没有档位：magpie 读不到就是 Efforts=nil，
// 模型选择器里根本不出现思考强度选项（这正是本字段存在的意义）。
func effortLevels(efforts []string) []map[string]any {
	out := make([]map[string]any, 0, len(efforts))
	for _, e := range efforts {
		e = strings.TrimSpace(e)
		if e == "" {
			continue
		}
		out = append(out, map[string]any{"effort": e})
	}
	return out
}

// applyModelInfoFields 把上游模型对象全字段（ModelInfo）按「空值省略」写出规则
// 合入 /v1/models 条目：name/description/credits/tags/vendor/能力旗标/
// max_allowed_size/reasoning_effort/reasoning_summary。CN 动态分支与 global
// 探测命中分支共用（两域模型对象同构），保证输出字段集一致。
// 不覆盖 id/object/created/owned_by 及调用方先前写好的基础字段；上游未下发的
// 字段（零值）整体省略——不编造。
func applyModelInfoFields(entry map[string]any, mi upstream.ModelInfo) map[string]any {
	if mi.Name != "" {
		entry["name"] = mi.Name
	}
	if mi.Description != "" {
		// 积分倍率前缀：从 "x0.05 credits" / "x0.29" 等格式提取纯数字，
		// 统一为 "[x0.05 credit]" 前缀拼入 description，方便下游面板直接展示。
		if mi.Credits != "" {
			entry["description"] = fmtCreditsPrefix(mi.Credits) + " " + mi.Description
		} else {
			entry["description"] = mi.Description // descriptionZh 中文描述
		}
	}
	if mi.Credits != "" {
		entry["credits"] = mi.Credits // 积分倍率原文（如 "x0.05"），仅展示
	}
	// 限时优惠（modelPromotions）：credits 是牌价，promo_* 是当前生效折扣。
	// 必须透出到 OpenAI 兼容的 /v1/models——远端客户端（子代理路由、CLI 工具）
	// 只读这个接口，看不到 promo 就会按牌价误判模型成本。
	// promo_active=true 仅表示「折扣已被 machine-readable 证实生效」（条目带
	// discount.factor）；badge-only 条目为 false，真实时段在 promo_note 里。
	if mi.PromoLabel != "" {
		entry["promo_label"] = mi.PromoLabel
		// 有标签就显式给布尔值：缺字段会让客户端把「不确定」当成「无折扣」，
		// 与 false 语义不同。false 表示「活动存在但当前无可证实的折扣」。
		entry["promo_active"] = mi.PromoActive
	}
	if mi.PromoNote != "" {
		entry["promo_note"] = mi.PromoNote
	}
	if mi.PromoFactor != nil {
		entry["promo_factor"] = *mi.PromoFactor
	}
	if mi.PromoCredits != "" {
		entry["promo_credits"] = mi.PromoCredits
	}
	if mi.PromoWindow != "" {
		entry["promo_window"] = mi.PromoWindow
	}
	if mi.PromoWindowKind != "" {
		entry["promo_window_kind"] = mi.PromoWindowKind
	}
	if mi.PromoPeakWindow != "" {
		entry["promo_peak_window"] = mi.PromoPeakWindow
	}
	if mi.PromoWeekdaysOnly {
		entry["promo_weekdays_only"] = true
	}
	if mi.PromoDerived {
		// 值由 hover 文案派生：官方改时段会自动跟随，但置信度低于上游
		// machine-readable 字段，客户端可据此决定是否二次确认。
		entry["promo_derived"] = true
	}
	if mi.PromoValidFrom != "" {
		entry["promo_valid_from"] = mi.PromoValidFrom
	}
	if mi.PromoValidUntil != "" {
		entry["promo_valid_until"] = mi.PromoValidUntil
	}
	if mi.PromoTimezone != "" {
		entry["promo_timezone"] = mi.PromoTimezone
	}
	if len(mi.Tags) > 0 {
		entry["tags"] = mi.Tags
	}
	if mi.Vendor != "" {
		entry["vendor"] = mi.Vendor
	}
	if mi.IsDefault {
		entry["is_default"] = true
	}
	if mi.SupportsImages {
		entry["supports_images"] = true // 多模态能力透出
	}
	if mi.SupportsReasoning {
		entry["supports_reasoning"] = true
		if mi.CanDisableThinking {
			entry["can_disable_thinking"] = true
		}
	}
	if mi.SupportsToolCall {
		entry["supports_tool_call"] = true
	}
	if mi.OnlyReasoning {
		entry["only_reasoning"] = true
	}
	if mi.MaxAllowedSize > 0 {
		entry["max_allowed_size"] = mi.MaxAllowedSize
	}
	if mi.ReasoningEffort != "" {
		entry["reasoning_effort"] = mi.ReasoningEffort
	}
	if mi.ReasoningSummary != "" {
		entry["reasoning_summary"] = mi.ReasoningSummary
	}
	// 多模态能力（2026-11-25）：magpie 的 live 模型目录只认 modalities.input，
	// 读不到就是「纯文本模型」——界面上图片附件直接禁用（实测：wb2api 把图片
	// 能力吞掉了）。这里显式下发 modalities，并附 OpenRouter 风格的
	// input_modalities / output_modalities；与既有 supports_images 并存，
	// 三种口径各喂一类客户端，互不覆盖。
	inputModalities := []string{"text"}
	if mi.SupportsImages {
		inputModalities = []string{"text", "image"}
	}
	entry["modalities"] = map[string]any{"input": inputModalities, "output": []string{"text"}}
	entry["input_modalities"] = inputModalities
	entry["output_modalities"] = []string{"text"}
	return entry
}

// modelList 模型列表：CN 模型输出统一加 "cn:" 前缀（gateway 路由协议，与 resolveModel
// 对称）；global.enabled=true 时追加 global: 前缀的国际版名单。
// 纯动态：动态拉取失败/无号 → 该域空列表，无静态兜底。
func (h *Handler) modelList() []map[string]any {
	out := make([]map[string]any, 0)
	// models.hidden 黑名单：快照外提，避免逐条目重复 Load。
	hidden := h.loadLive().HiddenModels
	for _, mi := range h.fetchDynamicModels() {
		if _, ok := hidden["cn:"+mi.ID]; ok {
			continue
		}
		// 先登记/更新限免截止时间，并处理「上游延长免费」的自动复活。
		// 必须在 Disabled 检查之前：否则已过期的旧 deadline 会先把模型过滤掉，
		// 永远走不到 SetDeadline / NoteFreeUntil。
		if h.cfg.TrialGuard != nil && mi.PromoValidUntil != "" {
			if t, err := time.Parse(time.RFC3339, mi.PromoValidUntil); err == nil {
				allDayFree := mi.PromoFactor != nil && *mi.PromoFactor == 0 && mi.PromoWindow == ""
				if allDayFree {
					if h.cfg.TrialGuard.NoteFreeUntil(mi.ID, t) {
						log.Printf(
							"INFO: [server] trial guard revived model=%s until=%s (new all-day free promo)",
							mi.ID, t.Format(time.RFC3339),
						)
					}
				} else if h.cfg.TrialGuard.SetDeadline(mi.ID, t) {
					log.Printf(
						"INFO: [server] trial guard revived model=%s until=%s (promo extended)",
						mi.ID, t.Format(time.RFC3339),
					)
				}
			}
		}
		// 试用守卫：仍被熔断的模型不列出。
		if h.cfg.TrialGuard != nil && h.cfg.TrialGuard.Disabled(mi.ID) {
			continue
		}
		entry := map[string]any{
			"id":       "cn:" + mi.ID,
			"object":   "model",
			"created":  1753600000,
			"owned_by": "workbuddy",
		}
		// context_length / max_output_tokens 四级查找（upstream.model_catalog）：
		// 上游动态值（maxInputTokens/maxOutputTokens）权威 → 静态种子表 →
		// model.json 本地缓存 → models.dev 按需拉取（异步不阻塞本次响应，拉到后
		// 写 model.json 供下次命中）→ 1M 兜底 / max_output_tokens 省略。
		// 上游零值不再透出假 131072（误导 Codex/ZCode 等按 context_length 提前
		// 截断、白白丢上下文）。
		entry["context_length"] = upstream.ContextWindowListingV4(mi.ID, mi.ContextWindow, h.cfg.Upstream.HTTP)
		if mo, ok := upstream.MaxOutputTokensListingV4(mi.ID, mi.MaxTokens, h.cfg.Upstream.HTTP); ok {
			entry["max_output_tokens"] = mo
		}
		// 上游模型对象全字段透出（name/描述/标签/倍率/能力旗标等，空值省略）。
		entry = applyModelInfoFields(entry, mi)
		// effort 能力透出——远端 supportedEfforts 权威，缺失落到 CN 静态兜底表
		// （客户端可发现档位，不再盲传）。无档位 → 省略字段。
		//
		// 字段名必须是 supported_reasoning_levels：这是 magpie（以及它读的
		// 其它 OpenAI 兼容客户端）唯一认的档位字段——magpie 的 liveModel 结构
		// 读的就是 supported_reasoning_levels，读不到就是 Efforts=nil，于是
		// 模型选择器里根本不出现思考强度档位。旧的 reasoning_supported_efforts
		// 是本项目自造的名字，客户端不认；两个都写，新旧客户端都能发现。
		if efforts, def := upstream.EffortListing("cn", mi.ID, mi.Efforts, mi.DefaultEffort); efforts != nil {
			entry["supported_reasoning_levels"] = effortLevels(efforts)
			entry["reasoning_supported_efforts"] = efforts
			if def != "" {
				entry["reasoning_default_effort"] = def
				entry["default_reasoning_level"] = def
			}
		}
		out = append(out, entry)
	}
	// global 模型名单：仅 GlobalEnabled=true 时列出（逃生门）。
	// 名单 = 纯动态探测结果（fetchGlobalModels，失败/无号 → 空）。
	if h.cfg.GlobalEnabled {
		// global 域 effort 能力三级查找：探测下发桶（权威）→ 静态兜底表 → 省略。
		// 先 fetchGlobalModels（内部探测并落 effort 桶），再按 id 取快照。
		globalIDs, globalAccount := h.fetchGlobalModels()
		// 探测对象形态的全字段条目（与 fetchGlobalModels 共享同一次探测缓存）：
		// 命中 id 才透出富字段；窄表/失败 → nil，按裸 ID 条目输出（不编造字段）。
		// globalAccount 为 nil（无 global 号）时返回 nil，跳过富字段映射。
		globalInfos := map[string]upstream.ModelInfo{}
		for _, mi := range h.cfg.Upstream.FetchGlobalModelInfos(globalAccount) {
			globalInfos[mi.ID] = mi
		}
		globalEfforts, globalDefaults := h.cfg.Upstream.GlobalEffortSnapshot()
		for _, id := range globalIDs {
			if _, ok := hidden["global:"+id]; ok {
				continue
			}
			entry := map[string]any{
				"id":       "global:" + id,
				"object":   "model",
				"created":  1753600000,
				"owned_by": "workbuddy",
			}
			// context_length / max_output_tokens 四级查找（与 CN 动态分支同口径）。
			var remoteCtx, remoteOut int64
			if mi, ok := globalInfos[id]; ok {
				entry = applyModelInfoFields(entry, mi)
				remoteCtx, remoteOut = mi.ContextWindow, mi.MaxTokens
			}
			entry["context_length"] = upstream.ContextWindowListingV4(id, remoteCtx, h.cfg.Upstream.HTTP)
			if mo, ok := upstream.MaxOutputTokensListingV4(id, remoteOut, h.cfg.Upstream.HTTP); ok {
				entry["max_output_tokens"] = mo
			}
			if efforts, def := upstream.EffortListing("global", id, globalEfforts[id], globalDefaults[id]); efforts != nil {
				entry["supported_reasoning_levels"] = effortLevels(efforts)
				entry["reasoning_supported_efforts"] = efforts
				if def != "" {
					entry["reasoning_default_effort"] = def
					entry["default_reasoning_level"] = def
				}
			}
			out = append(out, entry)
		}
	}
	// 两域同名的模型再补一条 all: 条目（网关统一决策，见 model_alias.go）。
	out = allRealmModels(out, hidden)
	disambiguatePromoNames(out)
	return out
}

// disambiguatePromoNames 给「同域内与兄弟模型重名」的优惠条目补上标签（来自报告者
// fork 的 d221c72，issue #286）：上游 hy4-flash-free 与 hy4-flash 都叫「Hy4 flash」，
// 一个 0 分、一个 x0.03——只认 name 的客户端里两行长一样，选了免费那行的可能实际
// 发出付费 id。名字唯一的条目不碰（多数优惠模型没有同名兄弟）；跨域同名也不碰，
// id 前缀本来就不同。
func disambiguatePromoNames(list []map[string]any) {
	key := func(e map[string]any) string {
		id, _ := e["id"].(string)
		realm := id
		if i := strings.IndexByte(id, ':'); i >= 0 {
			realm = id[:i]
		}
		name, _ := e["name"].(string)
		return realm + "|" + name
	}
	count := map[string]int{}
	for _, e := range list {
		count[key(e)]++
	}
	for _, e := range list {
		name, _ := e["name"].(string)
		label, _ := e["promo_label"].(string)
		if name == "" || label == "" || count[key(e)] < 2 {
			continue
		}
		e["name"] = name + "（" + label + "）"
		count[key(e)]-- // 同名同标签的兄弟只改一条，够区分即可
	}
}

// fetchGlobalModels 返回 global 模型名单（纯动态探测结果）及被探测账号。
// 缓存/失败回落封在 upstream.FetchGlobalModels（内部 1h + 5min 负缓存）。
// 本方法只负责"何时探测"：池中无 global 账号 → 空名单 + nil 账号（零上游调用）。
// 返回的 acct 供调用方在同一账号上取富 ModelInfo（FetchGlobalModelInfos 与
// FetchGlobalModels 共享缓存，不会触发第二次上游探测）。
// GlobalEnabled=false 时 modelList 已不进入本分支（逃生门在调用方 gate）。
func (h *Handler) fetchGlobalModels() ([]string, *auth.Auth) {
	acct := h.cfg.Pool.PickExcludingForRealm(nil, "", "global")
	if acct == nil {
		return nil, nil
	}
	return h.cfg.Upstream.FetchGlobalModels(acct), acct
}

// fetchDynamicModels 从第一个可用 CN 账号拉模型列表（含 contextWindow/maxTokens），
// 缓存 10min。
// 选号与 /panel/api/models 完全同口径（AvailableUIDsForRealm("cn") 首个 + AuthByUID），
// 而非 Pool.Pick()：Pick 无 realm 过滤，混合池里可能选中 global 号去打 CN 端点，
// 表现为偶发失败/面板与 /v1/models 两套目录（PR #38 报告并给出的选号修复）。
// 缓存 + 5min 负缓存按既有语义**保留**（#38 原案整体删除缓存被拒）：公开端点逐请求
// 实时拉取 = 每次 2 个上游探测，客户端周期性刷新模型列表会持续打上游；上游故障时
// 无冷却窗口，客户端重试即放大请求量——负缓存正是为此设计（见 handler_test 吸收
// 上游 9832283 的注释）；且 cachedModelsSnapshot（gateway_hint 判定）依赖缓存写入。
func (h *Handler) fetchDynamicModels() []upstream.ModelInfo {
	dynamicModelsCache.RLock()
	if len(dynamicModelsCache.ids) > 0 && time.Since(dynamicModelsCache.fetched) < dynamicModelsTTL {
		out := dynamicModelsCache.ids
		dynamicModelsCache.RUnlock()
		return out
	}
	// 失败负缓存：冷却期内不再请求上游。
	if !dynamicModelsCache.lastFail.IsZero() && time.Since(dynamicModelsCache.lastFail) < modelsFetchFailCooldown {
		dynamicModelsCache.RUnlock()
		return nil
	}
	dynamicModelsCache.RUnlock()

	uids := h.cfg.Pool.AvailableUIDsForRealm("cn")
	if len(uids) == 0 {
		return nil
	}
	acct := h.cfg.Pool.AuthByUID(uids[0])
	if acct == nil {
		return nil
	}
	infos, err := h.cfg.Upstream.FetchModels(acct)
	if err != nil || len(infos) == 0 {
		// 拉取失败只进负缓存（5min lastFail），不 NoteError：NoteError 喂的是 chat
		// 熔断器，models 端点偶发 5xx 跨界惩罚 chat 通道健康的账号；
		// models 拉取失败 ≠ 账号 chat 不可用。
		// 只在真正打上游失败时记一行（负缓存期内前面已直接 return，不会刷屏）：
		// 此前这里静默，CN 域不可达时 /v1/models 只剩 global 模型却毫无线索。
		if err == nil {
			err = fmt.Errorf("models api returned empty list")
		}
		log.Printf("WARN: [server] /v1/models: CN 模型目录拉取失败（%s 内不再重试，cn: 模型暂不列出）: %v",
			modelsFetchFailCooldown, err)
		dynamicModelsCache.Lock()
		dynamicModelsCache.lastFail = time.Now()
		dynamicModelsCache.Unlock()
		return nil
	}
	dynamicModelsCache.Lock()
	dynamicModelsCache.ids = infos
	dynamicModelsCache.fetched = time.Now()
	dynamicModelsCache.lastFail = time.Time{} // 成功则清空负缓存
	dynamicModelsCache.Unlock()
	return infos
}

// cachedModelsSnapshot 只读模型目录缓存（TTL 内快照）；缓存冷/空 → nil。
// 不发起任何上游调用（hint 判定用：错误路径加一次 FetchModels 网络调用既拖慢
// 错误响应、又污染上游调用语义）。
func cachedModelsSnapshot() []upstream.ModelInfo {
	dynamicModelsCache.RLock()
	defer dynamicModelsCache.RUnlock()
	if len(dynamicModelsCache.ids) == 0 || time.Since(dynamicModelsCache.fetched) >= dynamicModelsTTL {
		return nil
	}
	return dynamicModelsCache.ids
}

func (h *Handler) chatCompletions(w http.ResponseWriter, r *http.Request) {
	// 客户端 IP 提取（按请求传递到 ChatStream，不透传时 upstream 侧忽略）；
	// 消除早年共享字段方案的并发交叉污染（issue：ClientIP 竞态）。
	clientIP := upstream.ExtractClientIP(r)
	// 请求体无大小上限（max_body_mb 已移除，对齐上游）：完整读入，超限类问题交由
	// 上游自然返回错误（其响应经既有错误分类链路透出，信息量更大）。#41 的截断
	// 防御语义保留在读错误路径——移除预拦截后，截断只可能来自客户端自己断流，
	// 读 body 出错就地 400，不把半截 JSON 喂上游 unmarshal 报 unexpected EOF 冤枉罚号。
	body, err := io.ReadAll(r.Body)
	if err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", "read body: "+err.Error())
		return
	}
	var peek struct {
		Stream bool   `json:"stream"`
		Model  string `json:"model"`
	}
	_ = json.Unmarshal(body, &peek)

	// 工具名名单：上游在没有 tools 的请求里会把工具调用吐成原生标记文本
	// （见 upstream/dsml.go），修复层用它做严格判定。名单来自「本请求声明的 tools」
	// 与「会话历史里出现过的工具名」两个来源——实测 tools 声明会在中转环节丢失，
	// 只认前者会让修复层在最需要它的场景下失效。
	// 在提示词/模型名改写之前取（那些改写不动 tools / messages[].tool_calls 子树）。
	declaredTools := upstream.ToolNameAllowlist(body)

	// 停摆判定用的工具名单：**只看本请求自己声明的** tools/functions，不含会话历史。
	//
	// 为什么不能用上面的合并名单：合并名单把「本请求声明的」和「历史里出现过的」
	// 混在一起，对**标记修复**是对的（那段正文里的工具标记是不是我们认识的工具），
	// 对**停摆判定**是错的——多轮会话里模型第 1 轮调了工具、第 2 轮给最终答案，
	// 第 2 轮 finish_reason=stop + 零 tool_calls 是**完全正常**的收尾。拿合并名单
	// 判，会把这种正常收尾误判成停摆 → 白白换号重试一次（多花一次上游调用 +
	// 让客户端多等一轮）。停摆的语义是「本轮本该调工具却没调」，只有本请求自己
	// 声明了 tools 才有「本该调」这回事。
	stallDeclaredTools := upstream.DeclaredToolNames(body)
	// 停摆判定的第二个必要条件：**历史里还没有工具结果**。
	//
	// 真实 agentic 客户端（DSH、Codex、Cline…）每轮都重发同一份 tools 声明，于是
	// 多轮会话的**正常收尾轮**（最终答案 + stop + 零 tool_calls）也满足「本请求声明
	// 了 tools」的表面条件——只看这一条会把每一次正常收尾都误判成停摆，每次多花
	// 一次上游调用 + 一次计费。
	//
	// 判据是「历史里出现过 role=tool 的结果」：有结果 = 工具**跑过了**，本轮正文
	// 就是最终答案 → 不是停摆；没有结果 = 上一轮刚要调工具、本轮正文就停住了 →
	// 正是停摆的现场。解析失败按「没有结果」处理（宁可多判一次，不放过真停摆）。
	stallHistoryHasResult := upstream.HistoryHasToolResult(body)
	// tool_choice 点名了要调某个函数 → 「零 tool_calls」是**确定**的停摆
	// （模型被明确要求调它却只回正文），此时不看历史。
	stallForcedTool := upstream.ToolChoiceForcesTool(body)

	// realm 前缀解析（D6）：model 名可能带 "[realm:]" 前缀。剥出 realm + bareModel，
	// bareModel 用于选号/粘性/出站 body 重写（前缀是网关侧路由协议，上游只认裸名）。
	// 裸名 → ("cn", 原串)，CN 现状零回归。
	realm, bareModel, realmExplicit, anyRealm := resolveModelDetailAll(peek.Model)
	// "all:" 前缀（网关统一决策）：先按两域此刻能服务该模型的账号数与可动用余额
	// 挑一个具体域，之后选号/粘性/计费/模型级负缓存全都用这个具体域。
	// 决策域随后选不出号时允许换到另一域（crossRealm），否则单域抖动就会让 all:
	// 变成「看起来有、实际打不通」的死型号。
	crossRealm := false
	if anyRealm {
		realm = h.cfg.Pool.PickRealmForModel(bareModel, h.cfg.GlobalEnabled)
		crossRealm = true
	}
	modelRate := ""
	if h.cfg.Upstream != nil {
		modelRate = h.cfg.Upstream.ModelRate(realm, bareModel)
	}
	// 跨域回退（issue #135）：只有裸模型名 + 显式开启 pool.cross_domain_fallback 时生效。
	// 语义 = 「裸名不绑定单一域」：首选域（裸名默认 cn）选不到可用号（账号级冷却/熔断/
	// 在途占满，或该域账号对这个模型 11102 后进入模型级负缓存）时，改用另一域再选一次；
	// 显式 cn:/global: 前缀保持原语义，永不回退。
	// "all:" 是显式前缀但域由网关决定，语义上等价于「一定允许换域」，上面已置 true。
	if !anyRealm {
		crossRealm = !realmExplicit && h.cfg.Pool.CrossDomainFallback()
	}

	// 请求级统计：出口即打一行表格日志（任何路径都会走到）。
	st := newChatStat(time.Now(), body, peek.Stream)
	if tr := requestTraceFrom(r); tr != nil {
		tr.stat = st
		// 来源在 ServeHTTP 入口采集（此时才知道开关与请求头），此处转交给统计对象，
		// 让 stdout 流水行与归档事件共用同一份来源值，两处不会漂移。
		st.clientIP, st.userAgent = tr.clientIP, tr.userAgent
		// request_id 也要同步：此前只有 images 路径设过，chat 行因此永远缺
		// `rid= | out= | try= | credit= ` 这一段——上游末帧 usage.credit（本次真实
		// 扣费）与付费/免费判断在流水里完全看不到，只能翻归档对 rid。
		st.requestID = tr.id
	}
	defer st.done()

	// models.hidden 黑名单：点名调用直接拒绝，不打上游、不占选号。
	// 与 /v1/models 的列表过滤对称（只藏列表不够，知道名字仍可硬调）。
	if hidden := h.loadLive().HiddenModels; modelHidden(hidden, realm, bareModel, anyRealm) {
		writeOpenAIErrorHint(w, http.StatusBadRequest, "model_unavailable",
			"model is hidden by gateway configuration, try another model", "")
		st.status = http.StatusBadRequest
		st.outcome = reqlog.OutcomeHTTPError
		return
	}

	// 试用守卫：模型一旦被观测到开始计费、限免到期或命中时段规则，后续请求
	// 直接拒绝，避免在不知情的情况下继续扣积分。返回 403 而不是 404，让客户端
	// 能区分「模型不存在」与「试用/限免结束被网关禁用」。
	if h.cfg.TrialGuard != nil {
		if entry, disabled := h.cfg.TrialGuard.DisabledEntry(bareModel); disabled {
			msg := "model " + bareModel + " disabled by trial guard: credit consumption observed after free trial"
			switch entry.Reason {
			case "promo_expired":
				msg = "model " + bareModel + " disabled by trial guard: free promo expired"
			case "window_blocked":
				msg = "model " + bareModel + " disabled by trial guard: outside the allowed time window"
			}
			writeOpenAIError(w, http.StatusForbidden, "trial_model_disabled", msg)
			st.status = http.StatusForbidden
			return
		}
	}

	// 11140 连坐闸（restrict.go 的第二道闸，跨请求生效）：同一域在短窗内被封的
	// 号数已达阈值 ⇒ 这个域正在被上游风控扫，**暂停派发**，而不是继续拿号去撞。
	// 503 + Retry-After 让客户端退避，同时把「换号/循环重试就能绕过」这条错路
	// 堵死（客户端在暂停期内的重试不消耗任何账号）。
	//
	// 只按域统计：cn 与 global 是两套独立上游（不同域名/风控名单/出口），cn 被
	// 连坐时 global 往往还健康，一起暂停等于人为放大故障面。
	if d := h.restrict.remaining(realm); d > 0 {
		secs := int(d.Seconds() + 0.999)
		w.Header().Set("Retry-After", strconv.Itoa(secs))
		writeOpenAIErrorHint(w, http.StatusServiceUnavailable, "account_restricted_hold",
			fmt.Sprintf("upstream restricted several accounts recently (403 / code 11140); dispatch paused for %ds to avoid further bans — do not rotate accounts or retry in a loop", secs),
			"wait for the restriction hold to expire or appeal to WorkBuddy; rotating accounts during a restriction wave gets more of them banned")
		st.status = http.StatusServiceUnavailable
		st.outcome = reqlog.OutcomeHTTPError
		return
	}

	tried := map[string]bool{}
	var lastErr error
	// stallRetry 记录本次请求已因「零 tool_calls 停摆」重试了几次（issue #149）。
	// 与 MaxRotate 独立：停摆重试消耗的是轮转名额（continue 会走下一轮），
	// 但它有自己的上限（cfg.ToolStallRetry），避免一次请求连续撞上多个停摆号。
	stallRetry := 0
	// stallFallback 保存停摆那一跳的**上游正文**：当重试预算用尽、或池里选不出
	// 第二个号时，把它原样返回给客户端（200）——上游确实答了（只是没调工具），
	// 丢掉它反而让客户端收到 503 no_healthy_account 并无限重试。
	var stallFallback map[string]any
	// modelBlock 记录本次是否因「模型级冷却」而选不到号（下方 acct==nil 分支填充）。
	// 默认零值 Blocked=false = 按既有的"没有可用账号"口径报错。
	var modelBlock pool.ModelBlockStatus

	// 会话粘性：从请求体提取会话键并解析绑定号（找不到/无效则 stickyUID 为空，走普通轮换）。
	// ExtractKey 与粘性开关解耦（issue #35 侧）：关闭粘性时会话头族的聚合主键仍按
	// 会话级（RequestIDForKey(sessKey)），不悄悄退化成轮级——提取本身与粘性无关。
	sessKey := session.ExtractKey(body)
	stickyUID := ""
	if h.cfg.Session != nil && sessKey != "" {
		// 按模型解析：绑定号在**当前模型**被 6004 限额时视为不可用 → 重新分配，
		// 而不是钉在限额号上反复失败（"限额后换不动号"的正解）。
		resolve := h.cfg.Session.ResolveForModel
		if h.cfg.Pool.StrategyForRealm(realm) != pool.WeightedRandom {
			resolve = h.cfg.Session.LookupForModel
		}
		if uid, ok := resolve(sessKey, peek.Model); ok {
			stickyUID = uid
		}
	}

	// 轮级聚合键：按 body 里最后一条 user 消息派生（同轮内所有上游调用同键，
	// 换 user 消息换键）。#170 起带会话键的客户端也统一走轮级（对齐官方桌面 CLI
	// 的 X-Conversation-Request-ID 轮级语义——TraceStartHook 每次 USER_PROMPT_SUBMIT
	// 清空重生成），故不再限 sessKey=="" 才计算；sessKey 由下方派生处以复合键方式
	// 入键（防不同会话同轮文本互撞）。
	// 必须在下方 prompt.Rewrite 之前取——改写会动 messages 内容，之后取会让键漂移。
	turnKey := session.TurnKey(body)

	// gateway_hint 判定所需的请求形态（image_url part）：在改写前取（与 turnKey
	// 同理）。11133「模型不支持图片」指向的前提。
	reqHasImage := imagePartIfPresent(body)

	// 在途租约：成功选中即占名额；函数出口（含成功 return 与 panic）统一释放。
	var heldUID string
	defer func() {
		if heldUID != "" {
			h.cfg.Pool.Release(heldUID)
		}
	}()
	releaseHeld := func() {
		if heldUID != "" {
			h.cfg.Pool.Release(heldUID)
			heldUID = ""
		}
	}
	// unbindSticky 解绑当前会话粘性号（stickyUID 非空时）。供「粘性号不可用/被抢」与 fail 共用。
	// 幂等：stickyUID 已空则空操作；不会误解绑其他轮的绑定。仅当 Session != nil 时 stickyUID 才会非空。
	unbindSticky := func() {
		if stickyUID != "" {
			h.cfg.Session.Unbind(sessKey)
			stickyUID = ""
		}
	}
	// fail 在轮转失败分支统一：释放租约 + 若失败号正是粘性号则解绑（下次请求重新分配）。
	fail := func(uid string) {
		releaseHeld()
		if stickyUID != "" && uid == stickyUID {
			unbindSticky()
		}
	}
	// failKeepBinding：只释放在途租约，**不解绑会话粘性**。
	//
	// 用途：请求级错误（内容拦截 / prompt 超长 / 图片无效 / 参数错 / 空内容）。
	// 这类错误与账号无关——同一个 body 换任何账号都会撞同样的上游判定。此时解绑
	// 粘性是**净损失**：客户端重试会被分配到另一个账号，账号级前缀缓存（prompt
	// cache）从零重算（几十万 token 的历史），首字延迟从 3~4 秒涨到 10~20 秒，
	// 用户观感是「报错一次缓存就永远不生效」。
	//
	// 参考 reporter 提交 2b210e9。fail 保留给真正该罚号的分支（账号封禁、
	// 上游 5xx 熔断、刷新失败等）。
	failKeepBinding := func(uid string) {
		releaseHeld()
	}
	// ttfb 首 token 等待（仅流式有观测；非流式传 0 = 无观测，速率不扣减）。
	// 显式入参而不是读 st.ttfb：后者在流式分支里是**调用之后**才赋值的，
	// 靠顺序传递会让将来重排代码时静默把速率算回旧的错口径。
	recordAttempt := func(uid string, delta pool.TokenUsageDelta, credit float64, hasCredit bool, started time.Time, ttfb time.Duration) {
		st.attempts++
		if delta.HasPromptTokens {
			st.promptTokens = delta.PromptTokens
		}
		if delta.HasCompletionTokens {
			st.completionTokens = delta.CompletionTokens
		}
		if delta.HasTotalTokens {
			st.totalTokens = delta.TotalTokens
		} else if delta.HasPromptTokens || delta.HasCompletionTokens {
			st.totalTokens = st.promptTokens + st.completionTokens
		}
		delta.Model = bareModel
		if delta.Model == "" {
			delta.Model = peek.Model
		}
		latency := time.Since(started)
		latencyMs := latency.Milliseconds()
		if latencyMs < 1 {
			latencyMs = 1
		}
		delta.HasLatencyMs = true
		delta.LatencyMs = latencyMs

		// HasCompletionTokens 是「本次有没有 token 观测」的独立判断，与速率怎么算
		// 无关，所以留在调用点；速率本身的边界（TTFB 缺失/超界）收在 tokensPerSecond。
		if delta.HasCompletionTokens {
			if tps, ok := tokensPerSecond(delta.CompletionTokens,
				time.Duration(latencyMs)*time.Millisecond, ttfb); ok {
				delta.HasTokensPerSecond = true
				delta.TokensPerSecond = tps
			}
		}
		h.cfg.Pool.RecordTokenUsage(uid, delta)

		// 用量时序记录。ok 以「上游是否给了 usage」判定：空 delta 意味着这次尝试
		// 没拿到任何 token 统计（传输错误 / >=400 / 解析失败），计为失败尝试。
		// 失败也计入请求数——否则重试放大在「用量」视图里看不见。
		if h.cfg.Usage != nil {
			realm := "cn"
			if a, ok := h.cfg.Pool.Status(uid); ok && a.Realm != "" {
				realm = a.Realm
			}
			h.cfg.Usage.Add(time.Now(), realm, uid, delta.Model, usage.Delta{
				PromptTokens:     delta.PromptTokens,
				HasPromptTokens:  delta.HasPromptTokens,
				CompletionTokens: delta.CompletionTokens,
				HasCompletion:    delta.HasCompletionTokens,
				TotalTokens:      delta.TotalTokens,
				HasTotal:         delta.HasTotalTokens,
				Credit:           credit,
				HasCredit:        hasCredit,
				HasCacheTokens:   st.hasCache,
				CacheHitTokens:   st.cacheHit,
				CacheMissTokens:  st.cacheMiss,
				ModelRate:        modelRate,
				LatencyMs:        delta.LatencyMs,
				HasLatency:       delta.HasLatencyMs,
				TokensPerSecond:  delta.TokensPerSecond,
				HasTPS:           delta.HasTokensPerSecond,
			}, delta.HasTotalTokens || delta.HasCompletionTokens || delta.HasPromptTokens)
		}

		// 试用守卫：上游一旦对监控名单内的模型返回 credit>0，说明免费试用/限免
		// 已结束、开始计费——立即熔断并持久化，后续请求直接拒绝。
		if h.cfg.TrialGuard != nil && hasCredit && credit > 0 {
			if h.cfg.TrialGuard.NoteCredit(delta.Model, credit) {
				if e, ok := h.cfg.TrialGuard.DisabledEntry(delta.Model); ok && e.FreeClaimUntil != nil {
					log.Printf(
						"WARN: [server] trial guard disabled model=%s credit=%.4f (charged despite declared free until %s; same claim will not revive)",
						delta.Model, credit, e.FreeClaimUntil.Format(time.RFC3339),
					)
				} else {
					log.Printf(
						"WARN: [server] trial guard disabled model=%s credit=%.4f (trial started billing)",
						delta.Model, credit,
					)
				}
			}
		}
	}

	// 系统提示词改写（出站前、轮转前；每个请求一次）。
	//   - custom：用自有提示词替换客户端 system/developer（从源头消灭 system 指纹误报）。
	//   - append：开头连续 system/developer 块后插自有提示词，既有消息逐字不动
	//     （客户端项目规范/工具约定与网关提示词并用，issue #129）。
	//   - passthrough + 降级期：换 Degraded 中性提示词直达，不再先撞 400。
	//   - passthrough / append 非降级期：透传客户端原始 system（append 则再插一条网关 system）。
	// 降级裁决：append 在降级期退化为 replace（Rewrite(Degraded)）——append 带
	// 指纹原文重试是确定性再撞墙，replace 是一次性最小抢救（issue #129 设计 §4）。
	degradedApplied := false
	if h.cfg.PromptMode == "custom" && h.cfg.PromptText != "" {
		body = prompt.Rewrite(body, h.cfg.PromptText)
	} else if h.cfg.PromptMode == "append" && h.cfg.PromptText != "" && !h.degrade.Active() {
		body = prompt.Append(body, h.cfg.PromptText)
	} else if (h.cfg.PromptMode == "passthrough" || h.cfg.PromptMode == "append") && h.degrade.Active() {
		body = prompt.Rewrite(body, prompt.Degraded)
		degradedApplied = true
	}
	// 渠道校验兜底：上游要求 messages[0] 必须是 system（首条 user 直接 400
	// 11-128「first message is not system prompt」，首条 developer 报
	// unapproved channel）——2026-10-20 真机实测三条对照。custom/append 天然
	// 以 system 开头，passthrough 透传客户端消息时可能首条就是 user，故这里统一
	// 兜一次。只补首条缺失这一种情况，其余消息逐字不动。
	body = prompt.EnsureSystemFirst(body, h.cfg.PromptText)

	// outbound model 名重写为 bareModel（D6）：realm 前缀是网关侧路由协议，
	// 上游不认前缀（global 账号也请求裸模型名）。裸名时 bareModel==peek.Model 恒等。
	if bareModel != peek.Model {
		body = rewriteModel(body, bareModel)
	}

	// 会话头族（issue #35）：后台按 X-Conversation-Request-ID（对话轮级）聚合请求，
	// 官方客户端一次 user send 内所有 tool call/重试/换号复用同一个 ID。此处**轮转
	// 循环外**生成一次，循环内每次出站原样复用 → 换号/重试/降级全部同 ID，后台不再
	// 碎片化（此前网关一个都不发，上游按 HTTP 请求逐条记账，同一对话几十上百个
	// RequestID）。
	//   - conversationID：body 提取（透传客户端原值，缺省空串——不伪造）；
	//   - conversationRequestID：入站 X-Conversation-Request-ID 透传优先，否则按
	//     粘性 key 进程内稳定生成；粘性 key 也空时走轮级兜底（TurnKey/TurnRequestID），
	//     无 user 消息时退化成本请求级随机——轮转内捕获一次即共享；
	//   - messageID 在 ChatHeaders 内每条消息生成（消息级独立，无需外部可见）。
	// ConversationID passes the client dialog id through. Clients that have none
	// (Anthropic / Claude Code traffic) fall back to the session key, otherwise
	// the upstream prompt_cache_key degrades into one constant per account and
	// every client on that account ends up sharing a single, constantly evicted
	// prefix-cache slot.
	convID := session.ResolveConversationID(body)
	if convID == "" {
		convID = sessKey
	}
	chatMeta := upstream.ChatMeta{ConversationID: convID}
	if v := r.Header.Get("X-Conversation-Request-ID"); v != "" {
		chatMeta.ConversationRequestID = v
	} else if turnKey != "" && sessKey != "" {
		// 轮级复合键：sessKey 入键防跨会话同轮文本互撞（#170 统一轮级）。
		chatMeta.ConversationRequestID = session.TurnRequestID(sessKey + ":" + turnKey)
	} else if turnKey != "" {
		// 无会话键客户端：纯轮级键（既有兜底语义不变，存量会话键值零漂移）。
		chatMeta.ConversationRequestID = session.TurnRequestID(turnKey)
	} else if sessKey != "" {
		// 残留空态兜底（无 user 消息/无可签名内容）：会话级聚合，好于请求级随机。
		chatMeta.ConversationRequestID = session.RequestIDForKey(sessKey)
	} else {
		// 无会话键也无轮级键：请求级随机（轮转内捕获一次即共享）。
		chatMeta.ConversationRequestID = session.TurnRequestID("")
	}
	chatMeta.TraceID = r.Header.Get("X-Trace-ID")

	// 轮转预算：MaxRotate 次**换号重试**机会（错误恢复用）。
	//
	// 停摆重试（issue #149）**不消耗**这份预算：它有自己的独立配额
	// （cfg.ToolStallRetry）。为什么分开——两种重试的失败形态完全不同：
	//   - 停摆重试 = 「同一份请求换个号再问一次」，失败形态高度相关（上游这会儿
	//     就是不肯调工具），换号成功率本来就低；
	//   - MaxRotate = 「换号去绕开一个**错误**」（限流/封禁/网络抖动），那才是
	//     真正的错误恢复能力。
	// 若停摆吃 MaxRotate 的名额，tool_stall_retry=3 就把错误恢复能力吃光
	// （实测：跳 1、2 停摆，跳 3 真 429 → 客户端直接吃 429，没人再救）。
	rotateUsed := 0
	// allowExtraIteration：本轮结束时的 continue 是否来自停摆重试（它不消耗
	// 轮转预算，因此即使 rotateUsed 已达上限也要允许再进一次循环体）。
	allowExtraIteration := false
	// busyWaited：本次请求是否已经为「全池被 14003 挡住」等过一次（只等一次）。
	busyWaited := false
	// slotWaited：本次请求是否已经为「号都在途占满」等过一次名额（只等一次）。
	slotWaited := false
	for attempt := 0; rotateUsed < h.cfg.MaxRotate || allowExtraIteration; attempt++ {
		allowExtraIteration = false
		// 退避序号：随尝试次数指数增长（backoffAfter 内部有封顶）。停摆重试也
		// 走同一退避（避免连续打同一个上游）。
		i := attempt
		if i > 8 {
			i = 8
		}
		// 选号：粘性号优先（PickByUIDForModel 已校验该模型可用性 + 在途未满），否则普通轮换。
		var acct *auth.Auth
		if stickyUID != "" {
			acct = h.cfg.Pool.PickByUIDForModel(stickyUID, bareModel)
			// 跨域回退开启且请求为裸名时，粘性号可以落在任一域（回退成功后绑定的是另一域
			// 的账号，下一轮不该被 realm 校验立刻解绑）。
			if acct == nil || (realm != "" && acct.Realm() != realm && !crossRealm) {
				// 粘性号在当前模型不可用（冷却/占满/该模型被 6004 限额）或 realm 不符 → 解绑，
				// 本次回落普通轮换。
				unbindSticky()
				acct = nil
			}
		}
		if acct == nil {
			// 模型感知 + realm 感知选号：模型非空时启用 6004 模型级冷却豁免
			// （healthyForModel），realm 谓词过滤跨域账号。
			pickRealm := realm
			if crossRealm && h.cfg.Pool.ServableForModelRealm(bareModel, realm) == 0 &&
				h.cfg.Pool.ServableForModelRealm(bareModel, otherRealm(realm)) > 0 {
				// 首选域此刻没有真正可服务的号（11102 模型级负缓存 / 账号级冷却 /
				// 在途占满），而另一域有 → 直接换域选号（issue #135）。先看健康度再选，
				// 避免拿全冷却兜底捞回来的旧域账号白撞一次上游。
				pickRealm = otherRealm(realm)
			}
			acct = h.cfg.Pool.PickExcludingForRealm(tried, bareModel, pickRealm)
			if acct == nil && crossRealm {
				// 该域选不到（并发抢名额/轮换耗尽/另一域刚冷却完）→ 另一域再试一次，
				// 保持尽力而为语义；tried 已记录失败号，轮转仍由 MaxRotate 封顶。
				acct = h.cfg.Pool.PickExcludingForRealm(tried, bareModel, otherRealm(pickRealm))
			}
		}
		if acct == nil {
			// 停摆重试后**选不出第二个号**：上游其实已经回过正文（只是没调工具），
			// 丢掉它改成 503 no_healthy_account 会让客户端把「模型给了答案」误读成
			// 「服务端没号可用」，并触发客户端无限重试（那才是真正的浪费）。
			// 有停摆正文就直接返回它（200）。
			if stallFallback != nil {
				writeJSON(w, http.StatusOK, stallFallback)
				st.status = http.StatusOK
				st.outcome = reqlog.OutcomeSuccess
				st.toks = completionTokens(stallFallback)
				log.Printf("WARN: [server] non-stream model=%s: no second account available after tool-stall — returning upstream content as-is",
					bareModel)
				return
			}
			// 全池被 14003（或 6004）挡住时**先等一次**再报 503（issue #46）。
			//
			// 以前这种情况立刻返 503：客户端几秒内连撞三次就熔断，用户侧表现为
			// 「经常断」。而上游其实只是间歇繁忙——同一分钟内既有 14003 也有成功，
			// 等几秒大概率就好了，比让客户端自己重试更可控。
			//
			// 判据收紧到三条同时成立才等：
			//   (a) 全池确实被挡（ModelBlockedForRealm.Blocked）；
			//   (b) 挡住的原因是**瞬时**的（Transient：14003/6004）。11102/11158 换号
			//       必然同样失败，等了也是白等，直接报不可重试；
			//   (c) 剩余冷却在上限内（modelBusyWaitMax）。
			// 只等一次、不占换号次数（与停摆重试同口径），等待期间未 Acquire
			// 故不占在途名额。
			if !busyWaited {
				if mb := h.cfg.Pool.ModelBlockedForRealm(bareModel, realm); mb.Blocked && mb.Transient && !mb.Until.IsZero() {
					if d := time.Until(mb.Until); d > 0 && d <= modelBusyWaitMax {
						busyWaited = true
						// 抖动**只加不减**（0~+25%）：早醒会在冷却没解除时醒来，
						// 这一次等待额度白花、客户端多等几秒照样拿 503；晚醒没有任何代价。
						wait := d + time.Duration(rand.Int63n(int64(d)/4+1))
						log.Printf("INFO: [server] model=%s: all accounts blocked by transient model busy, waiting %v for one retry (earliest unblock %s)",
							bareModel, wait.Round(time.Millisecond), mb.Until.Format(time.RFC3339))
						select {
						case <-time.After(wait):
						case <-r.Context().Done():
						}
						if r.Context().Err() != nil {
							break // 客户端已断连：等待无意义，走末端错误
						}
						allowExtraIteration = true
						continue
					}
				}
			}
			// 上游 issue #117：全池该模型没号，但原因不是冷却/停牌，而是**号都在途
			// 占满**——两号池里一号撞 6004 锁模型后只剩 3 个名额，第 4 个并发请求
			// 必然 503，其实只差几百毫秒就有名额。此时等一个名额再重选一次，
			// 而不是立刻 503「没有可用账号」。
			//
			// 放在 14003 busy-wait 之后：那是有解封时刻的确定性等待，优先级更高。
			// 只等一次；等待期间不占在途名额；等待不算一次换号（i-- 后重试）。
			if !slotWaited && h.cfg.Pool.SlotWaitForRealm(bareModel, realm) {
				slotWaited = true
				log.Printf("INFO: [server] model=%s realm=%q: all healthy accounts at in-flight cap, waiting up to %s then retry once (issue #117)",
					bareModel, realm, slotWaitCap)
				if !waitForSlot(r.Context(), h.cfg.Pool, bareModel, realm) {
					break // 客户端已断连：不必再等
				}
				attempt-- // 等待不算一次尝试：名额留给真正的尝试
				continue
			}
			st.status = http.StatusServiceUnavailable
			// 记下"是不是模型级阻塞"。选号返回 nil 有两种完全不同的成因：
			//   (a) 池子真的没有可用号（账号级冷却/在途占满/积分保底）；
			//   (b) 号都在，但每个号都对这个模型处于模型级冷却（11102/11158/6004）。
			// 两者此前都报 no_healthy_account，导致「模型不可用」被读成「号全挂了」。
			// 在这里取一次快照，供下方错误构造区分（issue #102 附带发现 1）。
			modelBlock = h.cfg.Pool.ModelBlockedForRealm(bareModel, realm)
			break
		}
		st.uid = acct.UID
		// 同步昵称：请求流水行只写 uid8 时无法直观看是哪一号，昵称随本次选号带入日志行。
		st.nick = acct.Nickname
		if crossRealm && h.cfg.Upstream != nil && acct.Realm() != realm {
			// 跨域回退命中：按实际服务域取积分倍率，用量/账本记的是真实域口径，
			// 而不是请求前缀声明的域。
			modelRate = h.cfg.Upstream.ModelRate(acct.Realm(), bareModel)
		}
		tried[acct.UID] = true

		// 占用在途名额：Pick 已跳过满额账号，此处 CAS 兜底并发抢名额的竞态。
		if !h.cfg.Pool.Acquire(acct.UID) {
			// 若被抢的正是粘性号，立即解绑并回落普通轮换，避免下一轮仍撞同一个
			// 满载粘性号再浪费一次 PickByUID 往返（语义与 fail()/PickByUID-nil 的解绑一致）。
			if stickyUID != "" && acct.UID == stickyUID {
				unbindSticky()
			}
			if !rotateBackoff(i, r.Context()) {
				// 客户端已断连：换号重试无意义，终止轮转走末端错误透传。
				break
			}
			continue // 最后一个名额被并发抢走 → 换号
		}
		heldUID = acct.UID

		// token 临近过期 → 先 refresh（失败冷却换号）
		if acct.NeedsRefresh(h.cfg.RefreshSkew) {
			if err := h.cfg.Upstream.RefreshToken(acct); err != nil {
				lastErr = err
				var ue *upstream.Error
				if errors.As(err, &ue) && ue.Kind == upstream.ErrSessionDead {
					h.cfg.Pool.Disable(acct.UID, "refresh session dead")
				} else {
					h.cfg.Pool.NoteError(acct.UID)
				}
				fail(acct.UID)
				if !rotateBackoff(i, r.Context()) {
					break // ctx 取消：终止轮转（refresh 失败换号退避）
				}
				rotateUsed++ // refresh 失败换号（错误恢复：消耗轮转预算）
				continue
			}
			if err := acct.SaveAtomic(); err != nil {
				// 刷新成功但落盘失败：下次启动会用旧 token，必须暴露
				log.Printf("ERR: [server] chat refresh acct=%s: save auth failed: %v", logfmt.Label(acct.UID, acct.Nickname), err)
			}
		}

		// 客户端 IP 按请求传递（PassthroughIP 开启时注入；消除共享字段竞态）。
		attemptStarted := time.Now()
		rc, status, respBody, terr := h.cfg.Upstream.ChatStreamContext(r.Context(), acct, body, clientIP, chatMeta)
		// 分类信封一次成型：upstream 已在错误路径返回 *upstream.Error（Kind +
		// Retry-After 头解析）。传输层错误（非 *Error）走抖动换号分支；防御分支
		// （terr 为 nil 但 status>=400，如 ErrNone 兜底）回落本地 Classify，双保险。
		var uerr *upstream.Error
		if errors.As(terr, &uerr) {
			status = uerr.Status
		}
		if uerr == nil && terr != nil {
			// 上游超时 / 停滞：**不换号、不罚号**。
			//
			// 超时不是账号的问题：同一份请求换到别的号，撞上的是同一个慢上游，
			// 只会把客户端拖到 MaxRotate × header_timeout（部署值 600s 时最坏
			// 约半小时），期间还给一串健康号喂连败计数。此前全仓没有任何超时
			// 识别，超时和"网络抖动"共用同一条换号路径。
			//
			// 判定三态：net.Error.Timeout()（ResponseHeaderTimeout / Client.Timeout）、
			// 显式 deadline（DeadlineExceeded / os.ErrDeadlineExceeded）、以及
			// **客户端仍在但 ctx 被取消**——那只能是我们自己的空闲看门狗掐的流，
			// 也就是上游停滞。客户端主动断连时 r.Context() 已取消，走下面的抖动分支。
			if isUpstreamTimeout(terr, r.Context().Err() != nil) {
				recordAttempt(acct.UID, pool.TokenUsageDelta{}, 0, false, attemptStarted, 0)
				st.status = http.StatusServiceUnavailable
				lastErr = fmt.Errorf("%w: %v", errUpstreamTimeout, terr)
				log.Printf("WARN: [server] upstream timeout acct=%s: %v (rotation stopped, account not penalized)",
					logfmt.Label(acct.UID, acct.Nickname), terr)
				break
			}
			// 网络层抖动：只换号，不喂熔断计数（传输层错误对连续失败连坐熔断过于严苛）。
			// 连败兜底（issue #114）：喂连败计数——连不上上游是「不知道原因的失败」，
			// 连败 N 次临时出池，单次/偶发不罚（NoteFailures 内部达阈才动作）。
			// 上游 client 已打 transport error 日志。
			recordAttempt(acct.UID, pool.TokenUsageDelta{}, 0, false, attemptStarted, 0)
			st.status = http.StatusServiceUnavailable
			lastErr = terr
			h.cfg.Pool.NoteFailures(acct.UID)
			fail(acct.UID)
			if !rotateBackoff(i, r.Context()) {
				break // ctx 取消：终止轮转（传输层错误换号退避）
			}
			rotateUsed++ // 传输层错误换号（错误恢复：消耗轮转预算）
			continue
		}
		if status >= 400 {
			recordAttempt(acct.UID, pool.TokenUsageDelta{}, 0, false, attemptStarted, 0)
			st.status = status
			var kind upstream.ErrKind
			if uerr != nil {
				kind = uerr.Kind
			} else {
				kind = upstream.Classify(status, string(respBody))
				uerr = &upstream.Error{Kind: kind, Status: status, Msg: string(respBody)}
			}
			// 内容拦截误报（passthrough/append 模式首遇）：判定为 system 指纹误报，
			// 触发降级到次日 00:00 CST，换 Degraded 中性提示词同请求内重试（append
			// 降级重试同样退化为 replace——原文在场只会确定性再撞 400）。
			// 第二次仍被拦（用户内容本身触发审核）→ 回内容防火墙错误（见下分支）。
			// 内容问题非账号问题：applyErrorPolicy 不罚账号（见 ErrContentBlocked 分支）。
			if kind == upstream.ErrContentBlocked && (h.cfg.PromptMode == "passthrough" || h.cfg.PromptMode == "append") && !degradedApplied {
				h.degrade.Trigger()
				body = prompt.Rewrite(body, prompt.Degraded)
				degradedApplied = true
				delete(tried, acct.UID) // 单账号池也能拿到重试机会（降级重试占一次名额）
				releaseHeld()
				log.Printf("content-blocked (likely fingerprint false positive) -> degraded prompt retry")
				rotateUsed++ // 内容降级重试（错误恢复：消耗轮转预算）
				continue
			}
			if kind == upstream.ErrContentBlocked {
				// 内容命中网关内容防火墙：立即回客户端，**不轮转**——换任何账号都会撞同一
				// 审核，轮转纯属浪费时间。不罚账号（ErrContentBlocked 分支无冷却/熔断/NoteError）。
				// error-passthrough：message 装上游 body 原文（code/msg/requestId 原样），
				// 不再改写成网关固定文案——客户端必须看到真实错误才能排查。
				h.applyErrorPolicy(acct.UID, kind, string(respBody), bareModel, uerr)
				failKeepBinding(acct.UID)
				msg := string(respBody)
				if strings.TrimSpace(msg) == "" {
					// 空 body 兜底：无上游原文可透传，保留可读分类文案（不编造原文）。
					msg = "content blocked by upstream content firewall"
				}
				writeOpenAIErrorHint(w, http.StatusBadRequest, "content_blocked", msg,
					h.hintOf(upstream.ErrContentBlocked, string(respBody), bareModel, reqHasImage, uerr))
				st.status = http.StatusBadRequest
				st.outcome = reqlog.OutcomeHTTPError
				return
			}
			// 11-128 / 11128「通道校验失败」：上游判定请求可能不是官方客户端发出
			//（displayMsg「请求被拦截，请重新发送」、displayTips「没通过渠道校验，
			// 可能不是官方客户端发出的」）。这是**请求形状/出口通道**的问题，不是账号
			// 的问题——账号本身健康（官方客户端可正常使用同一账号），故 applyErrorPolicy
			// 对 ErrChannelRefused **零动作**（不冷却/不熔断/不 NoteFailures）。
			//
			// **必须继续轮转**：上游的 11-128/11128 判定并非只看出口 IP——issue #197
			// 的实测（用与网关完全一致的出站头部直连上游）显示：同一时刻，被记成
			// 「禁用」的号稳定 400 11-128，而**另一个健康号稳定 200**。上游风控是
			// **按账号**判定的（账号自身的历史风险画像），换号确实可能换到能过的号。
			// 另有出站头部本身按账号不同（企业号带 X-Userinfo，个人号不带），
			// 故「所有号出站头一致」的前提也不成立。
			//
			// 因此这里**不 fail-fast**：只换号、绝不罚号，让轮转去找那个能过的号。
			// 轮转耗尽后由末端映射给 400 + channel_refused（不是 503
			// no_healthy_account——后者把确定失败的请求伪装成「服务端过载」，客户端
			// 会无限重试）。
			if kind == upstream.ErrChannelRefused {
				h.applyErrorPolicy(acct.UID, kind, string(respBody), bareModel, uerr)
				fail(acct.UID)
				lastErr = &upstream.Error{Kind: kind, Status: status, Msg: string(respBody), RetryAfter: uerr.RetryAfter}
				if !rotateBackoff(i, r.Context()) {
					break
				}
				rotateUsed++ // 11-128 通道校验换号（错误恢复：消耗轮转预算）
				continue
			}
			// 11115「prompt is too long」：立即透传上游原文回客户端，**不罚号不轮转**
			// ——上下文超限是请求的问题（同一 body 换任何号都超限，白扔健康号配额；
			// 与 WAF IP fail-fast 同哲学：确定与账号无关的错误直接终止轮转）。
			// applyErrorPolicy ErrPromptTooLong 分支零动作，fail 只释放租约。
			// message 装上游 body 原文（含真实 token 数与上限值——上游原文是最有价值
			// 的错误信息，客户端必须看到，禁止固定词覆盖）。
			if kind == upstream.ErrPromptTooLong {
				h.applyErrorPolicy(acct.UID, kind, string(respBody), bareModel, uerr)
				failKeepBinding(acct.UID)
				writeOpenAIErrorHint(w, http.StatusBadRequest, "prompt_too_long", promptTooLongMessage(string(respBody)),
					h.hintOf(upstream.ErrPromptTooLong, string(respBody), bareModel, reqHasImage, uerr))
				st.status = http.StatusBadRequest
				st.outcome = reqlog.OutcomeHTTPError
				return
			}
			// 图片格式/数据无效：立即透传上游原文回客户端，不罚号不轮转。
			// 同一 body 换账号仍是同样的解析结果，轮转只会放大无效请求。
			if kind == upstream.ErrImageInvalid {
				h.applyErrorPolicy(acct.UID, kind, string(respBody), bareModel, uerr)
				failKeepBinding(acct.UID)
				msg := string(respBody)
				if strings.TrimSpace(msg) == "" {
					msg = "image request was rejected by upstream"
				}
				writeOpenAIErrorHint(w, http.StatusBadRequest, "image_invalid", msg,
					h.hintOf(upstream.ErrImageInvalid, string(respBody), bareModel, reqHasImage, uerr))
				st.status = http.StatusBadRequest
				st.outcome = reqlog.OutcomeHTTPError
				return
			}
			// 11151「a message has empty content」：某个 text 段是空串/缺失。出站前
			// payload.go 的 guardEmptyTextParts 已经补位，走到这里是兜底（补位没覆盖的
			// 端点/形态）。仍按请求级错误 fail-fast：同一 body 换任何账号都是同一处拒绝，
			// 轮转只会白打整池并喂连败，末端还会把必然失败的请求伪装成「账号不可用、
			// 稍后重试」（503 no_healthy_account），客户端于是无限重试。
			// 客户端可操作的是删掉那条空消息或换新会话——hint 里已经写明。
			if kind == upstream.ErrEmptyContent {
				h.applyErrorPolicy(acct.UID, kind, string(respBody), bareModel, uerr)
				failKeepBinding(acct.UID)
				msg := string(respBody)
				if strings.TrimSpace(msg) == "" {
					msg = "a message in the request history has empty content"
				}
				writeOpenAIErrorHint(w, http.StatusBadRequest, "empty_content", msg,
					h.hintOf(upstream.ErrEmptyContent, string(respBody), bareModel, reqHasImage, uerr))
				st.status = http.StatusBadRequest
				st.outcome = reqlog.OutcomeHTTPError
				return
			}
			// 11102「model [X] service info not found」：模型 id 在上游不存在（大小写敏感，
			// display name 不算 id）。这是**模型级**答复——换遍全池都是同一句（issue #280
			// 实测三个号 4.1s 一字不差），轮转只会白打号、给每号写一笔 (账号,模型) 负缓存，
			// 末端还回「model_unavailable + 换个账号重试」这种反向建议。立即 400 透传原文。
			if kind == upstream.ErrModelMissing && crossRealm {
				// 裸模型名 + 已开启跨域回退（issue #135）：11102 可能只是「本域目录里没有
				// 这个模型」，另一域的账号也许有。先按模型级不可用让出这个号，让选号侧的
				// ServableForModelRealm 归零后把裸名请求换到另一域再试一次；两域都没有时
				// 才由末端错误如实回 400 model_unavailable。
				//
				// 这里**不**沿用请求级 fail-fast：那正是 issue #280 要修「换遍全池」的反面
				// ——开关开着时换域是有效恢复路径，不是无效轮转。写负缓存只为驱动选号侧
				// 的换域判定，账号本身不罚（failKeepBinding 只释放在途租约）。
				h.cfg.Pool.BlockModelBackoff(acct.UID, bareModel, upstream.ModelBlockReasonFor(string(respBody)))
				failKeepBinding(acct.UID)
				if !rotateBackoff(i, r.Context()) {
					break
				}
				rotateUsed++
				continue
			}
			if kind == upstream.ErrModelMissing {
				h.applyErrorPolicy(acct.UID, kind, string(respBody), bareModel, uerr)
				failKeepBinding(acct.UID)
				msg := string(respBody)
				if strings.TrimSpace(msg) == "" {
					msg = "upstream does not have this model id"
				}
				writeOpenAIErrorHint(w, http.StatusBadRequest, "model_unavailable", msg,
					h.hintOf(upstream.ErrModelMissing, string(respBody), bareModel, reqHasImage, uerr))
				st.status = http.StatusBadRequest
				st.outcome = reqlog.OutcomeHTTPError
				return
			}
			// 请求体解析失败（11101）：与 11115 / 图片无效同一哲学——同一 body 换任何
			// 账号都是同样的解析结果，轮转只会放大无效请求（每号一次上游调用 +
			// rotateBackoff 占用在途名额）。更要紧的是：继续轮转后末端会落到
			// 「其余保持 503」，把确定失败的请求伪装成"账号不可用、稍后再试"，
			// 客户端于是对必然失败的请求无限重试。立即透传上游原文回 400。
			if kind == upstream.ErrBadParams {
				h.applyErrorPolicy(acct.UID, kind, string(respBody), bareModel, uerr)
				failKeepBinding(acct.UID)
				msg := string(respBody)
				if strings.TrimSpace(msg) == "" {
					msg = "chat request body was rejected by upstream"
				}
				writeOpenAIErrorHint(w, http.StatusBadRequest, "bad_params", msg,
					h.hintOf(upstream.ErrBadParams, string(respBody), bareModel, reqHasImage, uerr))
				st.status = http.StatusBadRequest
				st.outcome = reqlog.OutcomeHTTPError
				return
			}
			// 6021「queue.full.title」渠道级容量满载：**不罚号不轮转**，立即透传
			// 上游原文回客户端（503 + upstream_busy）。上游集群排队打满时换任何
			// 账号都撞同一堵墙——按限流处置会逐号软冷却，实测 2 秒绞杀整池健康号
			// （2026-10-15 实案），且换号白撞把无效请求放大 MaxRotate 倍。客户端
			// 按 SDK 退避重试即可；等待窗口过去渠道恢复即成功。
			if kind == upstream.ErrUpstreamBusy {
				h.applyErrorPolicy(acct.UID, kind, string(respBody), bareModel, uerr)
				// 只释放在途租约，**不解绑会话粘性**（参考 reporter 提交 4830686）。
				// 6020/6021 排队满、11134 供应商过载都是渠道/供应商级容量信号，与账号
				// 无关；解绑粘性会让客户端重试换号 ⇒ 账号级前缀缓存从零重算
				// （几十万 token），首字延迟从 3~4 秒涨到 10~20 秒。
				releaseHeld()
				msg := string(respBody)
				if strings.TrimSpace(msg) == "" {
					msg = "upstream capacity is full (queue.full); retry after a short wait"
				}
				// 上游若给了 Retry-After（秒 / retry-after-ms / x-ratelimit-reset），
				// 原样带给客户端，让 SDK 用上游的真实等待窗口退避，而不是自己瞎猜。
				// 上游没给就不编造（宁缺勿滥：臆造一个等待时长比不给更糟）。
				if uerr != nil && uerr.RetryAfter > 0 {
					w.Header().Set("Retry-After", strconv.Itoa(int((uerr.RetryAfter+time.Second-1)/time.Second)))
				}
				writeOpenAIErrorHint(w, http.StatusServiceUnavailable, "upstream_busy", msg,
					h.hintOf(upstream.ErrUpstreamBusy, string(respBody), bareModel, reqHasImage, uerr))
				st.status = http.StatusServiceUnavailable
				st.outcome = reqlog.OutcomeHTTPError
				return
			}
			// lastErr 携带完整 body（uerr.Msg 在 upstream 侧截断 200 字符，透传语义
			// 要求原文全量）+ Kind/RetryAfter（末端映射与冷却时长共用）。
			lastErr = &upstream.Error{Kind: kind, Status: status, Msg: string(respBody), RetryAfter: uerr.RetryAfter}
			h.applyErrorPolicy(acct.UID, kind, string(respBody), bareModel, uerr)
			fail(acct.UID)
			// 11140 连坐保护的第一道闸（restrict.go）：账号级限制命中即**停手**——
			// 本请求不再换号。换号在上游看来就是「同一个请求挨个号去撞」，只会把
			// 更多健康号送进风控名单（实测一次请求能把 5 个健康号打成 11140）。
			// 第二道闸（同域连坐）已在 noteRestriction 内部记账，下一个请求在入口
			// 就被 503 拦下，不必在这里等。
			//
			// 503 + account_restricted_hold（而不是笼统的 no_healthy_account）：
			// 「号被上游限制」与「服务端没号可用」是两件事，客户端按前者去等/申诉，
			// 按后者会无脑重试。原文照透（含 requestId，申诉要用）。
			if h.noteRestriction(acct, kind, string(respBody)) {
				msg := strings.TrimSpace(string(respBody))
				if msg == "" {
					msg = "upstream rejected this account as restricted (code 11140, unusual activity)"
				}
				if d := h.restrict.remaining(acct.Realm()); d > 0 {
					w.Header().Set("Retry-After", strconv.Itoa(int(d.Seconds()+0.999)))
				}
				writeOpenAIErrorHint(w, http.StatusServiceUnavailable, "account_restricted_hold", msg,
					"stop rotating accounts: this account was flagged as restricted (code 11140). Wait for the hold to expire, or appeal to WorkBuddy (submit feedback) to lift the restriction")
				st.status = http.StatusServiceUnavailable
				st.outcome = reqlog.OutcomeHTTPError
				return
			}
			// WAF IP 级 fail-fast（优先于 rotateBackoff 退避——IP 级拦截时退避无意义）：
			// 该次 WAF 403 喂入 IP 级状态机，若激活（短窗多号命中，IP 被拦而非账号）
			// 则立即终止轮转——继续换号只会把请求放大 MaxRotate 倍打同一出口 IP，
			// 加重风控。账号级软冷却已在上方 applyErrorPolicy 照常记账。
			if kind == upstream.ErrWafBlock && h.wafIP.noteWaf(acct.UID) {
				break
			}
			if !rotateBackoff(i, r.Context()) {
				break // ctx 取消：终止轮转（分类错误换号退避）
			}
			rotateUsed++ // 分类错误换号（错误恢复：消耗轮转预算）
			continue
		}
		// 成功判定与粘性绑定一律**延后到这一跳真正成功之后**（见下方流式/非流式分支）：
		// 上游「200 已开流 + 一帧 error」是真实形态（6004 限流、内容拦截、审核），
		// 此前在读第一帧之前就 NoteSuccess + 清 11102 负缓存 + 绑粘性 → 被限流的号
		// 记成健康、粘性把会话钉死在它身上，后续每一轮都打同一个限流号。
		if peek.Stream {
			// 流式：透传结束后立即关闭上游 body，避免 defer 在轮转场景下堆积 fd。
			st.status = http.StatusOK
			// 续写救援层（来自 reporter fork continue.go）：夹在上游 body 与统计/透传之间。
			//
			// 它读出上游帧、边读边原样交给下游，只在「模型说完一段就停、而上下文里
			// 明明还有活要干」时向上游再要一段（narration/toolonly 两条救援）。对正常
			// 流是纯透传：帧内容、顺序、[DONE] 都不变，唯一的差别是 narration 救援会
			// 在等待下一段时补 `: keepalive` 注释帧（SSE 注释行，客户端按规范忽略）。
			//
			// 为什么接在 stats 之前：续写段的 usage 也要计入本次请求的记账（上游每段
			// 各给一份 usage，末帧口径会少记前面几段）；cont.billedUsage() 就是合并后
			// 的那份，见下方 recordAttempt。
			cont := newContinueReader(r.Context(), h.cfg.Upstream, acct, body, clientIP, chatMeta, rc)
			cont.narrationOff = h.loadLive().NarrationOff
			defer cont.Close()
			stats := newChatStatsReaderSince(cont, st.start)
			// gateway_hint（SSE）：成功状态 200 已开流，中途 error 帧透传时附加
			// hint 字段（hintFn 惰性求值——正常流零开销，只有真撞到 error 帧才
			// 组装请求上下文做判定）。
			// errFrame：上游 error 帧原文（观察者旁路采集），用于流尾的账号处置。
			var errFrame string
			// 标记修复：上游在没有 tools 的请求里会把工具调用吐成原生标记文本，
			// 这里在透传前还原成 delta.tool_calls（见 upstream/dsml.go）。
			// 第二个参数为 true = 名单为空时启用弱判定——tools 声明在链路上丢失是
			// 实测最常见的泄漏成因，只做严格判定等于对主场景不设防。
			repair := upstream.NewMarkupRepair(declaredTools, true)
			// 零 tool_calls 停摆探测器（issue #149）：流式路径**不重试**（帧已写给
			// 客户端收不回来），只做观测——判定口径与非流式一致（见 DetectToolStall）。
			stallDetect := upstream.NewStreamToolStallDetector(stallDeclaredTools, stallHistoryHasResult, stallForcedTool)
			sErr := upstream.StreamHint(w, stats, upstream.FrameHintFunc(func() upstream.HintContext {
				return h.hintContext(bareModel, reqHasImage)
			}), upstream.WithErrorFrameObserver(func(payload string) { errFrame = payload }),
				upstream.WithMarkupRepair(repair),
				upstream.WithFrameObserver(stallDetect.Observe),
				// 流结束观测：上游没发 [DONE] 就 EOF = 流被截断 → 零 tool_calls 是
				// 「帧没到齐」而不是「模型不调工具」→ 不判停摆（与非流式同口径）。
				upstream.WithStreamEndObserver(stallDetect.MarkTruncated))
			switch {
			case upstream.IsEmptyStreamError(sErr):
				// 上游 200 但空流（0 有效帧）：StreamHint 已写 error 帧 + [DONE]
				// 兜底（HTTP 头已发出只能 200），但这是上游缺陷不是成功——日志/
				// 状态收敛到 502 观测，与非流式 Aggregate 空流→502 upstream_parse
				// 同语义（此前 `_ =` 吞错把失败流记成 200，运维看到假成功）。
				// 只认 IsEmptyStreamError：客户端断连的写失败不误标（人已走，
				// 502 观测没有意义）。
				st.status = http.StatusBadGateway
				st.outcome = reqlog.OutcomeStreamError
				log.Printf("WARN: [server] stream acct=%s model=%s: empty upstream stream (200+0 frames)", logfmt.Label(acct.UID, acct.Nickname), bareModel)
			case errFrame != "":
				// 上游以 error 帧报错（6004 限流 / 内容拦截 / 审核）：按帧内容分类并
				// 处置账号——**不记成功、不清 11102 负缓存、不绑粘性**。此前这些动作
				// 在流开始前就做了，于是一个正在限流的号被当成健康号，粘性还会把
				// 整个会话钉在它身上，后续每轮都失败。
				kind := upstream.FrameKind(errFrame)
				h.applyErrorPolicy(acct.UID, kind, errFrame, bareModel, nil)
				// 11140 连坐保护（restrict.go）：流式这一跳**无法再换号**（头已写出、
				// 错误帧也已透传给客户端），所以这里不 break，只把这次命中记进同域
				// 连坐计数——短窗内被封号数到阈值时，后续请求在入口就被 503 拦下，
				// 不再挨个号去撞同一波风控。账号本身已由 applyErrorPolicy 处置。
				h.noteRestriction(acct, kind, errFrame)
				st.status = http.StatusServiceUnavailable
				st.outcome = reqlog.OutcomeStreamError
				log.Printf("WARN: [server] stream acct=%s model=%s: upstream error frame kind=%s payload=%s",
					logfmt.Label(acct.UID, acct.Nickname), bareModel, kind, logfmt.Truncate(errFrame, 200))
			case sErr != nil:
				// 客户端写失败（断连）：上游帧无恙，账号健康——账号侧照常记成功
				// （与 default 同语义），请求日志归为 Interrupted（人已走，未完成）。
				st.outcome = reqlog.OutcomeInterrupted
				h.cfg.Pool.NoteSuccess(acct.UID)
				h.cfg.Pool.BlockModelClear(acct.UID, bareModel)
				if sessKey != "" && h.cfg.Session != nil {
					h.cfg.Session.Bind(sessKey, acct.UID)
				}
			default:
				// 真成功：这一跳读完且上游没有报错，才记成功并让粘性跟上。
				st.outcome = reqlog.OutcomeSuccess
				h.cfg.Pool.NoteSuccess(acct.UID)
				// 11102 负缓存清命：该账号该模型实测成功，立即解除避让（不必等 TTL 到期）。
				// BlockModelClear 按 "11102" reason 前缀识别，只清 11102 条目、不碰 6004 独立冷却。
				h.cfg.Pool.BlockModelClear(acct.UID, bareModel)
				// 粘性跟随最终成功号：本轮成功的账号成为该会话的粘性绑定（覆盖旧绑定）。
				// 若 sticky 号失败、轮换到别的号成功，这里把会话重绑到新号，多轮对话下一跳不再随机抽。
				if sessKey != "" && h.cfg.Session != nil {
					h.cfg.Session.Bind(sessKey, acct.UID)
				}
			}
			credit, hasCredit := stats.Credit()
			total, hasTotal := stats.TotalTokens()
			hasCredit = validUsageCost(credit, hasCredit, total, hasTotal)
			bill := stats.Usage()
			// 续写救援会把一次请求拆成多段上游调用，每段各给一份 usage；stats 只看末帧，
			// 用它记账会漏掉前面几段（救援越多漏得越多）。cont.billedUsage() 给出各段
			// 合并后的 usage，有就用它（token 明细、credit、total 一并取），没有则回落
			// stats 口径——单段请求两者等价。
			if u := cont.billedUsage(); u != nil {
				bill, credit, total, hasCredit = billedDelta(u)
			}
			if hit, miss, ok := stats.CacheTokens(); ok {
				st.cacheHit, st.cacheMiss, st.hasCache = hit, miss, true
			}
			recordAttempt(acct.UID, bill, credit, hasCredit, attemptStarted, stats.TTFB())
			// WARN 信号放 recordAttempt 之后：st.promptTokens 此时才是本次的观测值。
			if st.hasCache {
				cacheMissWarn.noteCacheTokens(bareModel, st.promptTokens, st.cacheHit, st.cacheMiss)
			}
			if n := repair.Converted(); n > 0 {
				// 修复命中：上游本来会把工具调用吐成正文标记，这里已还原成 tool_calls。
				// 打一行便于运维确认「这次不再空转」以及统计发生率。
				//
				// 同时告诉停摆探测器：上游**确实调了工具**（只是吐成了文本标记），
				// 否则流式会判停摆、非流式（先修复再判定）不判——同一形态两种口径。
				stallDetect.MarkRepaired(n)
				log.Printf("INFO: [server] stream acct=%s model=%s: repaired %d native tool call(s) from assistant text (tool names known=%d)",
					logfmt.Label(acct.UID, acct.Nickname), bareModel, n, len(declaredTools))
			} else if m := repair.Seen(); m > 0 {
				// 识别到标记却没还原：说明判定没过（工具名不合规 / 块内夹带正文 /
				// 参数畸形）。单独记一行，排障时能一眼区分「没识别到」与「识别到但拒绝」。
				log.Printf("WARN: [server] stream acct=%s model=%s: saw %d native tool call block(s) but repaired none (tool names known=%d)",
					logfmt.Label(acct.UID, acct.Nickname), bareModel, m, len(declaredTools))
			}
			// 零 tool_calls 停摆观测（issue #149）：流式**不重试**（帧已写给客户端），
			// 只记录观测。判定口径与非流式一致：声明了 tools 却零 tool_calls 且 stop 收尾。
			streamStall := stallDetect.Info()
			if streamStall.Suspect {
				st.toolStall = true
				st.toolStallText = streamStall.ContentLen
				log.Printf("WARN: [server] stream acct=%s model=%s: zero-tool_call stall (declared tools=%d, text_len=%d, finish=%s) — upstream answered with text only, tools not invoked",
					logfmt.Label(acct.UID, acct.Nickname), bareModel, streamStall.DeclaredTools, streamStall.ContentLen, streamStall.FinishReason)
			}
			st.ttfb = stats.TTFB()
			// usage 缺失时保留 chatStat.toks 的 -1 哨兵（观测缺失 → 显示 "-"），
			// 不写入零值——否则「没观测到 usage」被伪造成「测得 0 token」，
			// 与非流式走 completionTokens 返回 -1 的口径不一致。
			if toks, hasUsage := stats.Tokens(); hasUsage {
				st.toks = toks
			}
			// 成本账本：末帧 usage 带 credit 与 token 总数时记录实测单价，
			// 供下次选号把免费/便宜的号排在前面。
			if hasCredit {
				st.credit = credit
				st.hasCredit = true
				// 成本账本：只在本次真的观测到 token 总数时记单价（分支口径，
				// 避免「有 credit 无 token」把单价算成 0）。上游 #104 在此直接
				// 记 total（该分支的 total 来自流式统计，无条件可用），此处保留
				// 分支的「有 token 才记」判定。
				if total, tok := stats.TotalTokens(); tok && total > 0 {
					h.cfg.Pool.NoteModelCost(acct.UID, bareModel, credit, total)
				}
				// 积分燃尽熔断计账（issue #229）：窗口内烧掉的积分超阈值 → 该号熔断。
				//
				// 与非流式同口径：**停摆的那一跳不能喂燃尽熔断**。停摆是上游行为
				// 缺陷，不是账号烧钱的证据——把「模型这一轮没调工具」记成「这个号在
				// 烧积分」会让熔断器误伤健康号（熔断开启的部署会中招）。停摆跳仍然
				// 记账（余额要准），只是不参与燃尽熔断的计账。
				//
				// 这里必须用 streamStall.Suspect 判定：与非流式保持一致，否则
				// 「同一形态两种口径」——非流式不喂、流式喂，熔断结果随请求模式
				// 漂移，统计与排障都失去意义。
				if !streamStall.Suspect {
					h.cfg.Pool.NoteBurn(acct.UID, credit)
				}
			}
			// 收上游 body：cont.Close() 会取消在途续写段并收走迟到段的上游 body，
			// 直接关 rc 会把那段 body 漏成 fd。
			cont.Close()
			return
		}
		resp, err := upstream.Aggregate(rc)
		rc.Close()
		if err != nil {
			recordAttempt(acct.UID, pool.TokenUsageDelta{}, 0, false, attemptStarted, 0)
			// 调用方先走了（前置 CDN 回源超时、客户端自带 timeout、用户点停止）：
			// 上游当时还在正常输出，网关本身没出错。此前一律记 502 upstream_parse，
			// 把「别人掐断」报成「上游故障」——运维看到的是一天十几次的 502，
			// 实际全是前置 CDN（EdgeOne 回源默认 15s 超时）掐的。
			//
			// 499 = nginx 的 client closed request，与真 5xx 一眼可分；连接已关，
			// 不写响应体（写了也发不出去）。上游真断（ctx 没取消、读到 EOF/畸形帧）
			// 仍走下面的 502 分支。
			if cerr := r.Context().Err(); cerr != nil {
				log.Printf("WARN: [server] sync acct=%s model=%s: 调用方断开（%v），上游输出已丢弃（CDN 回源超时常见于 EdgeOne 默认 15s）",
					logfmt.Label(acct.UID, acct.Nickname), bareModel, cerr)
				st.status = 499
				st.outcome = reqlog.OutcomeInterrupted
				return
			}
			// 上游流解析失败：客户端还没看到任何输出，回 502 并告知原因。
			writeOpenAIError(w, http.StatusBadGateway, "upstream_parse", err.Error())
			st.status = http.StatusBadGateway
			st.outcome = reqlog.OutcomeHTTPError
			return
		}
		// 非流式路径不会经过 continueReader。浏览器完成控制标记如果被当成
		// 普通正文返回，Codex 会把回合直接判完成；这里做同样的单次续写保护。
		//
		// 只收这一段是刻意的：同一 hunk 里 reporter 还夹带了「空截断救援（starved）」，
		// 那套依赖 upstream 的档位输出预算下限与关思考重发，本仓库没有移植。
		if marker := browserCompleteAggregateText(resp); marker != "" {
			declared, toolTurn := bodyToolShape(body)
			if declared || toolTurn {
				// 预算参数传 0：本仓库没有「档位输出预算下限」特性（不抬下限）。
				if rb, ok := browserCompleteRetryBody(body, resp, 0); ok {
					if rc2, st2, _, e2 := h.cfg.Upstream.ChatStreamContext(r.Context(), acct, rb, clientIP, chatMeta); e2 == nil && st2 < 400 && rc2 != nil {
						if resp2, e3 := upstream.Aggregate(rc2); e3 == nil {
							rc2.Close()
							// 记账口径：本仓非流式一律按最终 resp 的 usage 计（不累加被丢弃的
							// 首跳）。reporter 那版把两跳 usage 求和（billUsage），依赖本仓没有
							// 的 starved/预算下限记账链，这里保持单跳口径并在日志里点明。
							log.Printf("INFO: [browser-complete] non-stream acct=%s model=%s: 记账只取被采纳的那一跳（上游共 2 次调用）",
								logfmt.Label(acct.UID, acct.Nickname), bareModel)
							resp = resp2
							log.Printf("INFO: [browser-complete] non-stream acct=%s model=%s: 检测到独立浏览器完成控制标记 → 续写一次真正任务",
								logfmt.Label(acct.UID, acct.Nickname), bareModel)
						} else {
							rc2.Close()
							log.Printf("WARN: [browser-complete] non-stream acct=%s model=%s: 续写聚合失败: %v",
								logfmt.Label(acct.UID, acct.Nickname), bareModel, e3)
						}
					} else {
						if rc2 != nil {
							rc2.Close()
						}
						log.Printf("WARN: [browser-complete] non-stream acct=%s model=%s: 续写请求失败（status=%d err=%v）→ 保留原始响应",
							logfmt.Label(acct.UID, acct.Nickname), bareModel, st2, e2)
					}
				}
			}
		}
		// 标记修复（非流式）：把正文里的原生工具调用标记还原成 message.tool_calls。
		// 只在「没有结构化 tool_calls」且「finish_reason 为 stop」时生效（见 dsml.go）；
		// 名单为空时走弱判定（tools 声明在中转环节丢失是常态）。
		mrepair := upstream.RepairAggregatedResponse(resp, declaredTools, true)
		if n := mrepair.Converted(); n > 0 {
			log.Printf("INFO: [server] non-stream model=%s: repaired %d native tool call(s) from assistant text (tool names known=%d)",
				bareModel, n, len(declaredTools))
		} else if m := mrepair.Seen(); m > 0 {
			log.Printf("WARN: [server] non-stream model=%s: saw %d native tool call block(s) but repaired none (tool names known=%d)",
				bareModel, m, len(declaredTools))
		}
		// 零 tool_calls 停摆检测（issue #149）：请求声明了 tools，模型却只回了正文
		// 并以 stop 收尾——工具一次没跑，客户端会按「正常完成」收尾，任务停在原地。
		//
		// 判定口径只按「零 tool_calls」（+ stop 收尾 + 历史里还没有工具结果 +
		// 本轮未被截断），**绝不按正文长度**：报告方的教训是按长度阈值判会把
		// glm-5.3 的停摆率算成 0%（它 3 次停摆的正文都是 1000+ 字符），实际按零
		// tool_calls 算是 13%。
		//
		// 这是**上游行为缺陷**，不是账号问题 → **绝不罚账号**（不冷却/不熔断/
		// NoteFailures/NoteError），只换号再问一次。流式路径不做重试（帧已写给
		// 客户端收不回来），只做观测。
		stall := upstream.DetectToolStall(resp, stallDeclaredTools, stallHistoryHasResult, stallForcedTool)
		// 账本记账**必须在停摆重试之前**：这一跳的上游调用**真的花了钱**（token +
		// 积分），重试只是再问一次，不会退回上一跳的消耗。若把记账放在重试之后，
		// 停摆的那一跳在账本上凭空消失 → 账号余额被高估（选号会继续往它身上派，
		// 实际上它已经在烧钱）+ 积分燃尽熔断（issue #229）漏计这一跳。
		credit, total, hasCredit := usageCreditTotal(resp)
		if usage, ok := resp["usage"].(map[string]any); ok {
			if hit, miss, okC := cacheTokensFromUsage(usage); okC {
				st.cacheHit, st.cacheMiss, st.hasCache = hit, miss, true
			}
		}
		recordAttempt(acct.UID, usageDeltaFromResponse(resp), credit, hasCredit, attemptStarted, 0)
		if st.hasCache {
			cacheMissWarn.noteCacheTokens(bareModel, st.promptTokens, st.cacheHit, st.cacheMiss)
		}
		// 成本账本（非流式）：从聚合响应的 usage 取 credit 与 token 总数。
		if hasCredit {
			st.credit = credit
			st.hasCredit = true
			h.cfg.Pool.NoteModelCost(acct.UID, bareModel, credit, total)
			// 积分燃尽熔断计账（issue #229）：窗口内烧掉的积分超阈值 → 该号熔断。
			//
			// 但**停摆的那一跳不能喂燃尽熔断**：停摆是上游行为缺陷，不是账号烧钱
			// 的证据——把「模型这一轮没调工具」记成「这个号在烧积分」会让熔断器
			// 误伤健康号（熔断开启的部署会中招）。停摆跳仍然记账（余额要准），
			// 只是不参与燃尽熔断的计账。
			if !stall.Suspect {
				h.cfg.Pool.NoteBurn(acct.UID, credit)
			}
		}
		if stall.Suspect {
			st.toolStall = true
			st.toolStallText = stall.ContentLen
			log.Printf("WARN: [server] non-stream model=%s acct=%s: zero-tool_call stall (declared tools=%d, text_len=%d, finish=%s) — upstream answered with text only, tools not invoked",
				bareModel, logfmt.Label(acct.UID, acct.Nickname), stall.DeclaredTools, stall.ContentLen, stall.FinishReason)
			// 留住这一跳的正文：重试预算用尽 / 池里选不出第二个号时原样返回。
			stallFallback = resp
			// 重试预算：配置的重试次数（默认 1）。重试时**换号**（同号重问大概率
			// 得到同样的停摆）。
			if stallRetry < h.cfg.ToolStallRetry {
				stallRetry++
				// 不罚号：fail() 只做「释放租约 + 解绑粘性」，**不含任何惩罚语义**
				// （不冷却/不熔断/不 NoteFailures/不 NoteError/不禁用）。
				//
				// 必须用 fail() 而不是 releaseHeld()：粘性绑定若不解绑，下一轮
				// PickByUIDForModel(stickyUID) 会**无视 tried** 再选中同一个停摆号
				// （该路径不查 tried）→ 「换号」变成空转，同一个号被问两遍，
				// 第二个号从来没被调用。实测：默认 session_sticky.enabled=true
				// 时 u1=2 次、u2=0 次；关掉粘性才是 u1=1/u2=1。
				fail(acct.UID)
				if !rotateBackoff(i, r.Context()) {
					break
				}
				// 停摆重试**不消耗**轮转预算（它有独立配额 cfg.ToolStallRetry），
				// 但要允许再进一次循环体 → allowExtraIteration。
				allowExtraIteration = true
				continue
			}
			// 重试预算用尽（或池里已经选不出第二个号）：**把这一跳的正文原样返回**
			// ——上游确实答了（只是没调工具），丢掉它改成 503 no_healthy_account 会
			// 让客户端把「模型给了答案」误读成「服务端没号可用」，并触发客户端
			// 无限重试（那才是真正的浪费）。
			log.Printf("WARN: [server] non-stream model=%s acct=%s: tool-stall retry budget exhausted — returning upstream content as-is",
				bareModel, logfmt.Label(acct.UID, acct.Nickname))
		}
		writeJSON(w, http.StatusOK, resp)
		st.status = http.StatusOK
		st.outcome = reqlog.OutcomeSuccess
		st.toks = completionTokens(resp)
		// 非流式同理：聚合成功（无 error 帧、非空流）才算这一跳成功，事后才记成功/绑粘性。
		h.cfg.Pool.NoteSuccess(acct.UID)
		h.cfg.Pool.BlockModelClear(acct.UID, bareModel)
		if sessKey != "" && h.cfg.Session != nil {
			h.cfg.Session.Bind(sessKey, acct.UID)
		}
		return
	}
	// 末端错误透传（error-passthrough）：上游返回的错误原样透传，不再规范化成固定文案。
	// 上游返回（*upstream.Error）→ error.message 装**上游 body 原文**（code/msg/
	// requestId 原样保留）。HTTP 状态码按 OpenAI 兼容口径映射类别：ErrSoftRate → 429
	// （限流语义、客户端应等待重试），其余保持 503。本地调度类错误（无可用账号/
	// 传输层抖动/非上游返回的 lastErr）→ 保留自有文案 no_healthy_account（本地错误
	// 没有上游原文可透传，不编造）。
	// 末端错误映射前补一次模型级快照。上面 `acct == nil` 分支已取过一次，但
	// **「轮转耗尽」这条退出路径没取**——而两者对客户端是同一件事（全池该模型都
	// 不可选）。不补的话：走选号失败分支报 503 model_busy + Retry-After，走轮转
	// 耗尽却落到通用 no_healthy_account 且没有 Retry-After（MaxRotate=1 时必现）。
	if !modelBlock.Blocked {
		modelBlock = h.cfg.Pool.ModelBlockedForRealm(bareModel, realm)
	}
	status := http.StatusServiceUnavailable
	code := "no_healthy_account"
	msg := "all accounts are temporarily unavailable, please retry later"
	// 上游超时：轮转已在传输层分支止损（见 isUpstreamTimeout），这里给一条**能区分**
	// 的文案，别混进"没有可用账号"——两者的排查方向完全不同。
	if errors.Is(lastErr, errUpstreamTimeout) {
		code = "upstream_timeout"
		msg = "upstream timed out: rotation stopped (another account would hit the same slow upstream), please retry later"
	}
	// gateway_hint（末端透传）：上游错误按 Kind + 原文 + 请求形态判定；本地调度类
	// 错误（无上游原文）固定 no_healthy_account hint。
	hint := upstream.NoHealthyAccountHint()
	// upstreamMsgPassed 记录 error.message 是否已被上游原文占据：模型级阻塞分支
	// 据此决定要不要覆盖 msg（上游原文优先，含 requestId）。
	upstreamMsgPassed := false
	var ue *upstream.Error
	if errors.As(lastErr, &ue) {
		hint = h.hintOf(ue.Kind, ue.Msg, bareModel, reqHasImage, ue)
		switch ue.Kind {
		case upstream.ErrSoftRate:
			status = http.StatusTooManyRequests
			code = "rate_limit_exceeded"
			msg = "rate limited: all accounts are cooling down, please wait a moment and try again"
		case upstream.ErrWafBlock:
			if h.wafIP.active() {
				// IP 级拦截措辞（fail-fast 终止路径）：网关出口 IP 被 WAF 拦截、
				// 轮转已止损、窗口过后自动解除。客户端提前重试无意义（换号不换 IP）；
				// 有上游原文时原文优先（下方统一）。
				code = "waf_ip_blocked"
				msg = "waf ip-level block: upstream firewall is blocking the gateway IP, rotation stopped; retry after the block window expires"
			}
		case upstream.ErrUpstreamBusy:
			// 6021 queue.full 渠道级容量满载（防御路径：正常已在轮转循环内
			// fail-fast 拦截）。503 + 可重试语义——上游原文（下方统一透传）
			// 含 requestId，客户端按 SDK 退避重试即可。
			code = "upstream_busy"
			msg = "upstream capacity is full (queue.full); retry after a short wait"
		case upstream.ErrChannelRefused:
			// 11-128/11128 通道校验失败：**正常的末端路径**（轮转耗尽后才到这
			// 里；轮转循环内不 fail-fast，因为上游风控是按账号判定的，换号可能
			// 换到能过的号——issue #197 的实测：同一时刻被记成「禁用」的号稳定
			// 400 11-128，而另一个健康号稳定 200）。
			// 400 + 不可重试语义：轮转已把所有可用号试过一遍，同一客户端指纹
			// 再发一次还是同样失败，让客户端去查指纹/代理，而不是无脑重试。
			code = "channel_refused"
			status = http.StatusBadRequest
			msg = "upstream rejected the request channel (it may not look like the official client); check user-agent/headers or an intercepting proxy"
		case upstream.ErrModelMissing, upstream.ErrModelBlocked:
			// 11102「模型 id 上游不存在」/ 11158「该账号类型无权限」：上游原文（下方统一透传）已经写清了原因，但
			// code 此前停在默认的 no_healthy_account —— 那是"服务端过载"的语义，
			// 客户端据此会不断重试（#81 里就是 503 → 客户端自动重试 5 次），而真正
			// 该做的是换个模型。用 400 + 明确的 code 把不可重试的性质讲清楚。
			code = "model_unavailable"
			status = http.StatusBadRequest
		}
		if s := strings.TrimSpace(ue.Msg); s != "" {
			// 上游原文优先：透传 code/msg/requestId，不拼接本地前缀。
			msg = s
			upstreamMsgPassed = true
		}
	}
	// 模型级阻塞覆盖上面的通用文案（放在最后 = 优先级最高）。
	//
	// 为什么能覆盖 code 而不丢信息：modelBlock.Reason 就是 BlockModelBackoff 存下的
	// 上游原因，已在 hint 里原样带出，所以覆盖 message 不会丢掉上游信息，反而补上
	// 了上游不会告诉客户端的两件事——「有几个号被挡」和「最早什么时候解封」。
	//
	// 用 400 而非 503：这是"你选的这个模型当前不可用"，不是"服务端暂时过载"。
	// 换号重试必然同样失败，客户端不该按可重试错误处理。
	if modelBlock.Blocked && modelBlock.Transient {
		// 瞬时原因（14003 模型繁忙 / 6004 模型限流）：号与权限都正常，只是这个模型
		// 这一刻排队满/超量。**必须给可重试语义**——此前一律 400 model_unavailable
		// 等于告诉客户端「换模型才有效」，DSH / Codex 据此不再重试，高峰期用户侧
		// 表现为「DeepSeek 用不了」，而官方客户端同一时刻还在正常排队（issue #24）。
		code = "model_busy"
		status = http.StatusServiceUnavailable
		if !upstreamMsgPassed {
			msg = "the model is temporarily busy at upstream on every account, retry after a short wait"
		}
		hint = fmt.Sprintf("model_busy: %d account(s) cooling down this model (transient)", modelBlock.Count)
		if !modelBlock.Until.IsZero() {
			hint += "; earliest unblock at " + modelBlock.Until.Format(time.RFC3339)
			if d := time.Until(modelBlock.Until); d > 0 {
				w.Header().Set("Retry-After", strconv.Itoa(int(math.Ceil(d.Seconds()))))
			}
		}
		if s := strings.TrimSpace(modelBlock.Reason); s != "" {
			hint += "; upstream: " + s
		}
	} else if modelBlock.Blocked {
		code = "model_unavailable"
		// 有上游原文时保留它（含 requestId，用户要拿去向上游反馈），只把"有几个号
		// 被挡、最早何时解封"这类本地调度信息放进 gateway_hint。
		if !upstreamMsgPassed {
			msg = "model is unavailable on every account (per-model cooldown), try another model"
		}
		hint = fmt.Sprintf("model_blocked: %d account(s) cooling down this model", modelBlock.Count)
		if !modelBlock.Until.IsZero() {
			hint += "; earliest unblock at " + modelBlock.Until.Format(time.RFC3339)
		}
		if s := strings.TrimSpace(modelBlock.Reason); s != "" {
			hint += "; upstream: " + s
		}
		status = http.StatusBadRequest
	}
	writeOpenAIErrorHint(w, status, code, msg, hint)
	st.status = status
	st.outcome = reqlog.OutcomeHTTPError
}

// tokensPerSecond 计算吐字速率（token/s），返回 (速率, 是否有意义)。
//
// 分母用「生成耗时」= 端到端耗时 - 首 token 等待（TTFB），不是端到端耗时。
//
// 为什么要减：不减的话，首 token 等待越长、报告速率被压得越低。同一模型换个
// 上游或网络，TTFB 从 0.3s 涨到 2s，速率能凭空掉一半——读起来像"模型变慢了"，
// 其实只是排队久了。issue #34 报的正是这个，维护者也确认「速率计算时并没有减去
// 首token到达时间」。
//
// ttfb<=0 表示没有观测：非流式回复天然没有「首个 data 帧」（日志里那一列记的是
// "-"）。此时不猜、不扣——凭空假定一个 TTFB 会把分母推向零、把速率抬成虚高，
// 比不扣更糟。只有真测到才扣。
//
// 同理，ttfb 不小于总耗时时（时钟粒度、或 TTFB 落在计时终点之后）退回端到端耗时，
// 避免零/负分母。token 数为负哨兵值（-1 = 观测缺失）时返回 false。
//
// 扣除后不足 minGenWindow 也退回端到端（issue #127）：ttfb 量的是「首个 SSE 帧
// 到达」，当上游把整个响应攒到最后一次性下发（假流式/中间层攒批刷新——首帧与
// 末帧几乎同时到）时，total−ttfb 只剩几毫秒，拿它当分母会把几百 token 除成
// 上万 tok/s 的幻数。这种形态下「生成时长」根本不可测，诚实的分母只有端到端。
//
// 用量账本（handler）与控制台流水行（logging.go）都走这一个函数：两处各算一遍时
// 口径漂移过一次（流水行漏扣 TTFB、与面板数字对不上），共用是防再次分叉的唯一办法。
func tokensPerSecond(completionTokens int64, total, ttfb time.Duration) (float64, bool) {
	if completionTokens < 0 || total <= 0 {
		return 0, false
	}
	gen := total
	if ttfb > 0 {
		if g := total - ttfb; g >= minGenWindow {
			gen = g
		}
	}
	return float64(completionTokens) / gen.Seconds(), true
}

// minGenWindow 可信生成窗口的下限：扣除 TTFB 后剩余窗口不足该值即视为「生成
// 时长不可测」，退回端到端耗时（见 tokensPerSecond 注释，issue #127）。
// 真流式下首帧到末帧通常铺满剩余窗口，200ms 远低于正常生成时长，不影响真实
// 快速输出（如缓存命中后的爆发）被如实报告。
const minGenWindow = 200 * time.Millisecond

// promptTooLongMessage 11115 透传 message：上游 body 原文（含真实 token 数/
// 上限值/requestId，客户端自行排查）；空 body 兜底为可读分类短文案（不编造原文）。
func promptTooLongMessage(body string) string {
	if strings.TrimSpace(body) == "" {
		return "prompt is too long"
	}
	return body
}

// usageCreditTotal 从聚合响应取 usage.credit 与 total_tokens（成本台账非流式入口）。
//
// 两个字段各自独立判定（issue #179 / #181）：此前要求 total_tokens>0 才返回 ok，
// 于是「上游给了 credit 但没给 total_tokens」的非流式响应整条**不记积分**——
// 「积分扣除历史」因此系统性少记（用户实测：消耗 2.4K 只记到 500~600）。
// 现在：credit 存在即返回 hasCredit=true，total 缺失只影响 token 口径
// （记 0 并不伪造 token 观测），两者互不牵连。
func usageCreditTotal(resp map[string]any) (credit float64, total int, ok bool) {
	usage, _ := resp["usage"].(map[string]any)
	if usage == nil {
		return 0, 0, false
	}
	c, hasCredit := usage["credit"].(float64)
	t, hasTotal := usage["total_tokens"].(float64)
	parsedTotal, validTotal := parseUsageTotalTokens(t)
	if !validTotal {
		// total_tokens 缺失/非法：token 口径记 0，但**保留 credit 观测**
		//（分支 issue #179 / #181 的修复：上游给了 credit 却没给 total_tokens 时，
		// 非流式响应整条不记积分，「积分扣除历史」会系统性少记）。
		// 上游 #104 在此直接返回 ok=false（两个字段都当作一体校验）——那会把
		// 「有 credit 无 token」整条丢掉，正是分支要修的回归，故此处保留分支语义。
		if !validUsageCredit(c, hasCredit) {
			return 0, 0, false
		}
		return c, 0, true
	}
	if !validUsageCost(c, hasCredit, parsedTotal, hasTotal) {
		return 0, 0, false
	}
	return c, parsedTotal, true
}

// validUsageCredit accepts only an explicitly present, finite, non-negative
// upstream credit value. Zero is valid and represents a confirmed free request.
func validUsageCredit(credit float64, present bool) bool {
	return present && !math.IsNaN(credit) && !math.IsInf(credit, 0) && credit >= 0
}

// parseUsageTotalTokens accepts a finite positive integer that fits the
// platform int used by the cost ledger.
func parseUsageTotalTokens(total float64) (int, bool) {
	if math.IsNaN(total) || math.IsInf(total, 0) || total <= 0 || math.Trunc(total) != total {
		return 0, false
	}
	parsed := int(total)
	if parsed <= 0 || float64(parsed) != total {
		return 0, false
	}
	return parsed, true
}

// validUsageCost applies the shared billing gate for stream and aggregate usage.
func validUsageCost(credit float64, hasCredit bool, total int, hasTotal bool) bool {
	return validUsageCredit(credit, hasCredit) && hasTotal && total > 0
}

// rotateBackoff 轮转间指数退避 + 抖动（WAF 403 修复 P0-2）：第 i 次轮转失败
// （continue 换号前）等待 backoffAfter(i)（500ms·2^i 封顶 8s，±25% 抖动），
// ctx 取消（客户端断连/优雅停机）返回 false——调用方立即终止轮转（客户端已走，
// 换号重试无意义）。退避是「换号前歇一下」让上游频控窗口滑过；正常单号请求
// （首次成功）不经过本函数，零开销。
func rotateBackoff(i int, ctx context.Context) bool {
	d := backoffAfter(i)
	if d <= 0 {
		return ctx.Err() == nil
	}
	if !sleepCtx(ctx, d) {
		log.Printf("WARN: [server] rotate backoff aborted: ctx cancelled")
		return false
	}
	return true
}

// errUpstreamTimeout 上游超时的哨兵：末端出口据此给出与「没号可用」可区分的文案。
var errUpstreamTimeout = errors.New("upstream timeout")

// isUpstreamTimeout 判断这一跳的失败是否属于「上游超时 / 停滞」。超时不是账号的
// 问题，换号注定白换（同一份请求撞同一个慢上游），必须止损：不轮转、不罚号。
// 三态判定见传输层错误分支的注释。
func isUpstreamTimeout(err error, clientGone bool) bool {
	if err == nil {
		return false
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return true
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, os.ErrDeadlineExceeded) {
		return true
	}
	return !clientGone && errors.Is(err, context.Canceled)
}

// applyErrorPolicy 按错误分类对账号施加冷却/禁用/熔断策略（最终版状态机）。
// kind 是唯一权威分类（来自 upstream.Classify / ChatStreamContext 的 *Error 信封），
// 此处不再按原始 status 二次判断。仅在 chatCompletions 轮转循环内调用：内容拦截
// 会立即 400 返回，其余种类 continue 换号（continue 前由 rotateBackoff 退避）。
//
// 十条路径，各司其职：
//   - ErrHardCredit → CooldownUntilTomorrow4AM：即时硬冷却到次日 04:00（等签到恢复）。
//   - ErrSoftRate → 优先对齐上游重置墙钟（带「将在 … 重置」时 6004 走模型级豁免、
//     非 6004 走账号级，均不指数堆加）；无重置时间才走有界退避。冷却时长优先采信
//     Retry-After 头（uerr.RetryAfter，body 文案墙钟之外的头形态来源）。
//   - ErrWafBlock → 账号级软冷却：**不 Disable**——WAF 403 是 IP/指纹维频控信号，
//     罚过即走、到期自愈。时长优先 Retry-After 头；缺失按 wafCooldownBase(60s)
//     起 · softStreak 指数、封顶 soft_rate_max 的既有 CooldownSoftRate 有界退避。
//     基数经 jitterDur 抖动（防多账号同相位冷却到期再聚团）。
//   - ErrNotFound → Cooldown(CoolSoft, notFoundCooldown 固定 60s)：短冷却防雪崩。
//   - ErrSessionDead → Disable：session 死亡，永久禁用（需人工重登）。
//   - ErrContentBlocked → 不罚账号；passthrough 首遇触发降级重试，最终仍拦则回 400。
//   - ErrBadParams → 不罚账号，且与 ErrPromptTooLong/ErrImageInvalid 同待遇：
//     调用方在轮转循环内即刻 400 透传原文终止（换号必然同样失败）。
//   - ErrPromptTooLong → 11115：请求的问题不是账号的问题。零动作（不冷却/不熔断/
//     不 NoteError、不喂连败），chatCompletions 已直接透传原文返回不轮转。
//   - ErrImageInvalid → 图片格式/数据无效：请求的问题不是账号的问题（同一 body
//     换任何号都会得到相同的解析错误）。零动作（不冷却/不熔断/不 NoteError、
//     不喂连败），chatCompletions 已直接透传原文返回不轮转。
//   - ErrModelBlocked → BlockModelBackoff：(账号, 模型) 11158 负缓存避让。11102 走
//     ErrModelMissing 的请求级分支（不写负缓存），唯一例外是裸名 + 跨域回退：那里
//     写负缓存只为驱动选号侧换域，见 chatCompletions 的 crossRealm 分支。
//   - ErrServer → NoteError：喂单一连续失败计数器 fails + 累计错误 errTotal，
//     达到 breakerThreshold 触发熔断（指数退避）。
//   - 其他（default：ErrClient/ErrNone）→ 只换号不罚（防雪崩），不喂熔断；ErrClient
//     额外喂连败计数（NoteFailures，issue #114）：未知 4xx 连败 N 次临时出池。
//
// body 仅在 ErrSoftRate/ErrAccountFault 分支用于解析重置时间/分野；model 为请求
// 携带的模型名。uerr 是 ChatStreamContext 返回的分类信封（可携带 RetryAfter）；
// 零值/防御路径下为 nil，冷却时长回落既有计算。
func (h *Handler) applyErrorPolicy(uid string, kind upstream.ErrKind, body, model string, uerr *upstream.Error) {
	switch kind {
	case upstream.ErrHardCredit:
		// 402 + 余额关键词即积分耗尽：同步冷却到次日 04:00（签到任务 09/21 点恢复），
		// 不需要异步核查（冗余）。立即换号。
		h.cfg.Pool.CooldownUntilTomorrow4AM(uid, "余额不足")
	case upstream.ErrSoftRate:
		// 统一对齐上游重置时间：只要 body 带「将在 … 重置」，无论业务 code 是
		// 6004 还是 11140 rate-limiting 等形态，都精确冷却到该墙钟、绝不指数堆加。
		//   - 模型级（6004）→ CooldownSoftForModel：写 modelCooldowns[model]，切模型豁免。
		//   - 账号级（非 6004）→ CooldownSoftRate：写账号级 until，不产生模型豁免。
		modelRateLimited := upstream.IsModelRateLimit(body)
		if resetAt, ok := upstream.ParseRateReset(body); ok {
			if modelRateLimited {
				h.cfg.Pool.CooldownSoftForModel(uid, h.softCooldown(), resetAt, model, "6004 model rate limit")
				return
			}
			h.cfg.Pool.CooldownSoftRate(uid, h.softCooldown(), resetAt, "429 rate limit")
			return
		}
		// body 无重置文案但带 Retry-After 头 → 冷却到该时刻（不做指数堆加）。
		// 头优先于「有界退避」，但低于 body 重置文案（文案是上游更权威的口径）。
		if uerr != nil && uerr.RetryAfter > 0 {
			h.cfg.Pool.CooldownSoftRate(uid, h.softCooldown(), time.Now().Add(uerr.RetryAfter), "429 rate limit (retry-after)")
			if modelRateLimited {
				h.cfg.Pool.RecordModelRateLimitAudit(uid, model, "6004 model rate limit (reset unknown)")
			}
			return
		}
		// 无重置时间 → 账号级有界退避（soft_rate 基数起、softStreak 翻倍、封顶
		// soft_rate_max；已在冷却中的兜底探测不翻倍）。基数取 h.softCooldown()
		// （热改优先），管理面板改 soft_rate 后立即生效。
		h.cfg.Pool.CooldownSoftRate(uid, h.softCooldown(), time.Time{}, "429 rate limit")
		if modelRateLimited {
			h.cfg.Pool.RecordModelRateLimitAudit(uid, model, "6004 model rate limit (reset unknown)")
		}
	case upstream.ErrWafBlock:
		// WAF 403（无业务信封拦截形态）。软冷却复用 CooldownSoftRate 家族：基数
		// wafCooldownBase（60s，抖动后落 [45s,75s]）、softStreak 指数升级、封顶
		// soft_rate_max、冷却中兜底探测不翻倍——全部继承既有语义。
		// Retry-After 头优先（WAF 拦截页可能带该头）。不 Disable。
		if uerr != nil && uerr.RetryAfter > 0 {
			h.cfg.Pool.CooldownSoftRate(uid, jitterDur(wafCooldownBase), time.Now().Add(uerr.RetryAfter), "waf 403 block (retry-after)")
			return
		}
		h.cfg.Pool.CooldownSoftRate(uid, jitterDur(wafCooldownBase), time.Time{}, "waf 403 block")
	case upstream.ErrSessionDead:
		// 12153（session 失效）**连续 3 次**才禁用，与 scheduler 的 keepalive
		// 口径一致（此前是「chat 里遇到 1 次就 Disable」）。
		//
		// 为什么统一成 3 次：12153 会在**上游偶发**地出现（token 刚好被别的
		// 客户端用掉、并发刷新撞车、上游瞬时风控），单次就杀号是历史误判的
		// 主要来源（13 个 disabled 号全是这么来的）。而 keepalive 侧早已是
		// 「连续 3 次才禁用」——两套策略并存意味着：同一个账号在 chat 里
		// 撞一次 12153 就被永久禁用（**且不自动恢复**，只能面板手动解冻），
		// 在 keepalive 里撞三次才禁用。口径必须一致。
		//
		// 连续计数由 Pool.NoteSessionDead 维护；任何一次成功（NoteSuccess）
		// 或 refresh 成功（ClearSessionDead）都会清零。
		if h.cfg.Pool.NoteSessionDead(uid) {
			log.Printf("WARN: [server] acct=%s: 连续 %d 次 12153 session dead — 禁用（需在面板解冻或重登）",
				logfmt.Label(uid, ""), pool.SessionDeadThreshold())
		}
	case upstream.ErrNotFound:
		// 404 短冷却（软冷却），防雪崩。固定 notFoundCooldown，不随 soft_rate 退避：
		// 偶发路径缺失不是限流信号，不该按限流惩罚升级。
		h.cfg.Pool.Cooldown(uid, pool.CoolSoft, notFoundCooldown, "upstream 404")
	case upstream.ErrAccountFault:
		// 账号级授权/配额故障按**业务码**分野（口径与 Classify 一致）：
		//   - 11140 + "request illegal" → 账号被上游限制（异常行为/风控）：硬禁用。
		//     解除只能由用户在 WorkBuddy 官方渠道申诉，重登无效。
		//   - 14017（trial not activated）→ register 未完成，补完 register 后可能自愈，
		//     **保持软冷却**（禁用会让用户补完 register 后仍无法用）。
		// 注意 11-128/11128 的 msg 同为 "request illegal"，但那是通道校验失败，已在
		// Classify 分流到 ErrChannelRefused，走不到这里。
		// 11140 的两条账号级形态（判据见 upstream/restrict.go）：
		//   - "request illegal" 家族（IsAccountRestricted）：账号授权风控；
		//   - 「账号存在异常行为 / unusual activity」限制文书（IsRestricted）：
		//     不带 "request illegal" 字样，历史口径滑到通用 4xx 兜底 → 只换号不
		//     罚号 → 同一请求顺着轮转把整池号送进风控（restrict.go 的连坐闸就是
		//     为这件事兜底）。
		// 两者的**惩罚**一致（硬禁用，解除只能申诉），差异只在理由文案；下面对
		// 429 的惩罚分级（瞬时限流只软冷却）对两者同样适用。
		if upstream.IsAccountRestricted(body) || upstream.IsRestricted(body) {
			// **惩罚强度按上游状态码分级**：
			//   - 429（瞬时限流）⇒ 只软冷却，**不永久禁用**。上游既然给了 429，
			//     语义就是「限流、几分钟自愈」；把它解释成「账号封禁」⇒ 一次
			//     限流高峰就永久 Disable 一个健康号（不可自愈、需人工申诉）——
			//     与 issue #197 要避免的「好号被误禁」同类，只是形态不同。
			//   - 其它状态码（400/403 等）⇒ 硬禁用：账号级风控，解除只能由
			//     用户在 WorkBuddy 官方渠道申诉，重登无效。
			//
			// 代价权衡：若上游真用 429+11140 表示封禁，本分级会把它降级成
			// 软冷却（账号恢复后再次撞同一错误并再被冷却）——可自愈；反之永久
			// 误禁不可自愈。两者不对称，故取软冷却。
			if uerr != nil && uerr.Status == http.StatusTooManyRequests {
				h.cfg.Pool.CooldownSoftRate(uid, h.softCooldown(), time.Time{}, "upstream 429 with account-restricted code (11140): soft cooldown, not a permanent ban")
				return
			}
			if upstream.IsRestricted(body) {
				// 限制文书形态：理由里点出「unusual activity」——用户按这个说法去
				// 申诉才对得上上游给出的事实（"request illegal" 是另一条形态）。
				h.cfg.Pool.Disable(uid, "account restricted by upstream (11140 unusual activity); appeal in WorkBuddy (submit feedback) to lift the restriction")
				return
			}
			h.cfg.Pool.Disable(uid, "account restricted by upstream (11140 request illegal); appeal in WorkBuddy (submit feedback) to lift the restriction")
			return
		}
		// reason 里带上**实际业务码**（旧口径写死 "14017"）。
		//
		// 进入本分支的非封禁账号级故障有两个来源：(a) accountFaultMarkers
		// 命中（"trial not activated" / "trial version is not yet activated"），
		// (b) 其它账号级标记。它们的业务码**不一定是 14017**（例如
		// `{"code":11140,"msg":"trial not activated"}` 的码是 11140）。写死
		// 14017 会让运维按错误方向排查（去查「试用未激活」，而实际是 11140
		// 账号级限制）。
		reason := "account fault"
		if code := upstream.BusinessCodeOf(body); code != "" {
			reason = "account fault (code=" + code + ")"
		} else {
			reason = "account fault (code=unknown)"
		}
		h.cfg.Pool.Cooldown(uid, pool.CoolSoft, h.softCooldown(), reason)
	case upstream.ErrChannelRefused:
		// 11-128 / 11128 通道校验失败（上游判定请求可能不是官方客户端发出，displayMsg
		// 就是「请求被拦截，请重新发送」）。账号本身健康——官方客户端可正常使用同一账号，
		// 这不是账号级故障，**不罚账号**（无冷却/熔断/NoteFailures）。与
		// ErrContentBlocked 同待遇：交给轮转继续尝试（上游风控按账号判定，换号
		// 可能换到能过的号——issue #197 实测）；轮转耗尽后由末端映射回
		// 400 + channel_refused，并把上游原文透传给客户端，提示排查客户端指纹。
	case upstream.ErrServer:
		// 5xx 上游故障：Classify 已把 ≥500 判为 ErrServer，在此喂熔断计数（不再手写 status>=500）。
		h.cfg.Pool.NoteError(uid)
	case upstream.ErrContentBlocked:
		// 内容策略拦截（误报）：内容问题非账号问题，不罚账号（无冷却/熔断/NoteError）。
		// passthrough 模式由 chatCompletions 内降级重试处理；custom 模式本不会到此分支。
	case upstream.ErrPromptTooLong:
		// 11115「prompt is too long」：请求的问题不是账号的问题（同一 body 换任何
		// 号都超限）。零动作（不冷却/不熔断/不 NoteError，同 ErrContentBlocked 待遇），
		// chatCompletions 已直接透传原文返回不轮转——该分支只为文档完备。
	case upstream.ErrImageInvalid:
		// 图片格式/数据无效：请求的问题不是账号的问题（同一 body 换任何号都会
		// 得到相同解析错误）。零动作，chatCompletions 已 fail-fast 透传。
	case upstream.ErrBadParams:
		// 请求体解析失败（400 + Unmarshal chat params failed / 11101）：发给上游的 body
		// 有问题（网关侧不再截断，均为客户端畸形 JSON）。换了账号照样 400，
		// 不罚账号（无冷却/熔断/NoteError，同 ErrContentBlocked 待遇）；chatCompletions
		// 已 fail-fast 400 透传原文、终止轮转——「换号可能有不同模型权限」属 11102
		// （ErrModelBlocked）的分类域，与本类无关。
	case upstream.ErrEmptyContent:
		// 11151 空 text 段：请求内容的问题（历史里某个 text 段是空串/缺失），同一 body
		// 换任何账号都是同样的拒绝。零动作（不冷却/不熔断/不 NoteError/不喂连败，同
		// ErrBadParams 待遇）；出站前 empty_text_part.go 已补位，走到这里说明补位没覆盖
		// 该形态/端点，chatCompletions 已 fail-fast 400 透传原文、终止轮转。
		//
		// 粘性绑定同样保留：空段是请求自身的问题，换号解决不了，解绑只会让客户端重试
		// 落到另一个号上、把账号级前缀缓存从零重算。
	case upstream.ErrUpstreamBusy:
		// 6021「queue.full.title」渠道级容量满载 / 11134「模型供应商过载」：
		// 账号余额健康、未限流、session 未死，换号也撞同一堵墙。零动作
		// （不冷却/不熔断/不 NoteError/不喂连败，同 ErrContentBlocked 待遇）；
		// chatCompletions 已 fail-fast 503 透传原文、终止轮转——该分支只为文档完备。
	case upstream.ErrModelMissing:
		// 11102「模型 id 在上游不存在」：**模型级**而非账号级——换遍全池同一句
		// （issue #280 实测三号一字不差）。零动作（不冷却/不熔断/不 NoteError/不喂连败，
		// 也不写 (账号,模型) 负缓存——那会把整池刷成「该模型不可用」），终止轮转与
		// 400 透传原文由 chatCompletions 的请求级分支负责。
	case upstream.ErrModelBlocked:
		// 11158「该账号类型无此模型权限」（11102 已在上面的请求级分支拦下）：
		// (账号, 模型) 负缓存避让。复用 modelCooldowns 机制（与 6004 同域），
		// 选号侧 healthyForModel 对该账号自动避开该模型。
		// 立即换号（本轮 continue），该账号该模型冷却，下次选号避开。
		h.cfg.Pool.BlockModelBackoff(uid, model, upstream.ModelBlockReasonFor(body))
	case upstream.ErrModelBusy:
		// 14003「该模型此刻繁忙」：**瞬时**的 (账号,模型) 级避让，10s 首档、封顶 1m。
		// 特意不走 BlockModelBackoff（那是 6h 起、封顶 24h 的确定性负缓存）——
		// 把间歇抖动停成整分钟不可用正是 issue #46 的实案。也不罚号（不 NoteError /
		// 不喂连败）：上游只是排队满了，账号与权限都健康。
		h.cfg.Pool.BlockModelBusy(uid, model, upstream.ModelBusyReasonFor(body))
	default:
		// 其余（ErrClient/ErrNone）：只换号不罚（防雪崩），不喂熔断。
		// ErrClient（未知 4xx）喂连败计数（issue #114）：连续 N 次该形态失败 →
		// 账号临时出池（NoteFailures 达阈降权），单次/偶发不罚（不误伤）。ErrNone
		// 到这里属防御路径（status>=400 但分类成功），语义不明不喂。
		if kind == upstream.ErrClient {
			h.cfg.Pool.NoteFailures(uid)
		}
	}
}

// ---------------------------------------------------------------------------
// helpers
// ---------------------------------------------------------------------------

// modelBusyWaitMax 「全池被瞬时模型繁忙挡住」时最多等多久再报 503（issue #46）。
//
// 10s 是实测折衷：上游 14003 的间歇周期在秒级，等 10s 能救回绝大多数；再长就会
// 逼客户端撞到自己的超时。测试里设 0 可关闭（与 rotateBackoffBase 同口径）。
var modelBusyWaitMax = 10 * time.Second

func writeJSON(w http.ResponseWriter, status int, v any) {
	raw, _ := json.Marshal(v)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(raw)
}

func writeOpenAIError(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, map[string]any{
		"error": map[string]any{
			"message": msg,
			"type":    "api_error",
			"code":    code,
		},
	})
}

// wafCooldownBase WAF 403 软冷却基数（建议 60s 起；抖动 ±25% 后落 [45s,75s]，
// 实际进入 CooldownSoftRate 后再按 softStreak 指数、封顶 soft_rate_max）。
// 与 SoftCooldown 分流的原因：WAF 403 是 IP/指纹维频控，信号比 429「账号级限流」轻
// （账号本身健康），但比 404 重（带粘性会连环）；60s 级的快速避让已足够让频控窗口
// 滑过。抖动复用 backoff.go jitterDur（单一来源）。
const wafCooldownBase = 60 * time.Second

// writeOpenAIErrorHint 同 writeOpenAIError，另在 error 对象上附加
// error.gateway_hint（hint 为空串时不带字段——未覆盖形态不编造）。
// message 仍是上游原文透传（hint 只做并列补充，绝不替换/包装 message）。
func writeOpenAIErrorHint(w http.ResponseWriter, status int, code, msg, hint string) {
	if hint == "" {
		writeOpenAIError(w, status, code, msg)
		return
	}
	writeJSON(w, status, map[string]any{
		"error": map[string]any{
			"message":      msg,
			"type":         "api_error",
			"code":         code,
			"gateway_hint": hint,
		},
	})
}

// imagePartIfPresent 是 hasImagePart 的前置闸门：hasImagePart 只认 content
// 数组形态，每次调用都要 json.Unmarshal 整个请求体，而绝大多数的请求根本
// 不带图。先用一次 bytes.Contains 扫原始字节，没有 "image_url" 就零解析返回
// false——调用点在每条请求的改写之前，省下的是热路径上每次一条的解析开销
// （长会话 body 可达数百 KB）。
func imagePartIfPresent(body []byte) bool {
	return bytes.Contains(body, []byte(`"image_url"`)) && hasImagePart(body)
}

// hasImagePart 报告聊天请求体是否携带多模态 image_url part（OpenAI 兼容形态
// messages[].content[] {type:"image_url"}）。畸形/其他形态一律 false（hint 侧
// 宁缺勿滥：判不出带图就不给「模型不支持图片」指向）。
func hasImagePart(body []byte) bool {
	var peek struct {
		Messages []struct {
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
	}
	if json.Unmarshal(body, &peek) != nil {
		return false
	}
	for _, m := range peek.Messages {
		// 纯文本的 system / 历史消息 content 是字符串，工具调用轮是 null：
		// 这两种形态解析成数组会失败，直接跳过即可——它们不该把别的消息里
		// 的图挡住（此前正是这里 continue 掉整条消息，导致混合形态漏检）。
		var parts []struct {
			Type string `json:"type"`
		}
		if json.Unmarshal(m.Content, &parts) != nil {
			continue
		}
		for _, p := range parts {
			if p.Type == "image_url" {
				return true
			}
		}
	}
	return false
}

// hintContext 组装 chatCompletions 的 gateway_hint 判定上下文：请求裸模型名 +
// 是否带图 + 模型目录 supports_images 声明（目录未收录 → ModelInCatalog=false，
// 不做「不支持」判定，防查不到误判）。仅错误路径调用（成功请求零开销）。
//
// 目录查询只读既有缓存快照（cachedModelsSnapshot），**不触发上游拉取**：错误路径
// 加一次 FetchModels 网络调用既拖慢错误响应、又污染上游调用语义（错误风暴时放大
// 请求量——与 WAF IP fail-fast 的「不放大请求量」哲学相悖）。缓存冷（最近 10min 未
// 拉过）→ ModelInCatalog=false，11133 退中性 hint（宁缺勿滥，不编造能力事实）。
func (h *Handler) hintContext(bareModel string, hasImage bool) upstream.HintContext {
	ctx := upstream.HintContext{Model: bareModel, HasImage: hasImage}
	if bareModel == "" {
		return ctx
	}
	for _, mi := range cachedModelsSnapshot() {
		if mi.ID == bareModel {
			ctx.ModelInCatalog = true
			ctx.ModelSupportsImages = mi.SupportsImages
			return ctx
		}
	}
	return ctx
}

// hintOf 末端错误透传的统一 hint 入口：kind + 上游原文 + 请求上下文 →
// gateway_hint 文案（upstream.GatewayHint 单一事实来源）。uerr 为 nil 时回落
// body 原文判定（防御路径）。transport 层错误（lastErr 非 *upstream.Error 且
// 上游没回 body）→ 无 hint（不编造）。
func (h *Handler) hintOf(kind upstream.ErrKind, body, bareModel string, hasImage bool, uerr *upstream.Error) string {
	msg := body
	if uerr != nil && uerr.Msg != "" {
		msg = uerr.Msg
	}
	return upstream.GatewayHint(kind, msg, h.hintContext(bareModel, hasImage))
}
