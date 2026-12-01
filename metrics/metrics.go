// Package metrics 提供进程内任务计数与任务耗时直方图，并以 Prometheus
// 官方客户端暴露 /metrics。
//
// 依赖 `prometheus/client_golang`（Prometheus 项目官方 Go 客户端，CNCF 毕业
// 项目）。选它而不是继续手写文本格式的理由：histogram/labels、testutil 与
// OpenMetrics 兼容性都由标准实现兜住；输出仍只含聚合计数，绝不出现任务
// 内容或上游响应体。
package metrics

import (
	"context"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

var (
	submitted prometheus.Counter
	running   prometheus.Gauge
	done      prometheus.Counter
	failed    prometheus.Counter
	recovered prometheus.Counter

	// 上游重试与 Token 成本（ADR-0021）：前者说明上游稳不稳，后者是账单口径。
	retries          prometheus.Counter
	promptTokens     prometheus.Counter
	completionTokens prometheus.Counter

	// 运行时治理（ADR-0022）：被预算/白名单拦下的任务数。
	budgetExceeded prometheus.Counter
	toolDenied     prometheus.Counter

	// 人工审批流（ADR-0027）：请求数刻画高危调用频次，决议数按 approve/reject 分标签。
	approvalRequests  prometheus.Counter
	approvalDecisions *prometheus.CounterVec
	suspended         prometheus.Counter

	// 任务端到端耗时，按终态分标签。直方图而不是平均值：p95 长尾才是
	// 排障与容量规划真正需要的信号。
	taskDuration *prometheus.HistogramVec

	// pendingSource / waitingApprovalSource 由装配层注入（见 Set*Source），
	// 在 scrape 时刻回调取数。用回调而不是让 metrics import store：架构 AST
	// 白名单里 metrics 的允许 import 集为空，反向依赖会直接让架构门禁失败。
	pendingSource         atomic.Pointer[countSourceFunc]
	waitingApprovalSource atomic.Pointer[countSourceFunc]

	registry = prometheus.NewRegistry()
)

// countSourceFunc 在 scrape 时刻返回某一非终态的任务数；存储故障时返回 error。
type countSourceFunc = func(context.Context) (int64, error)

func init() {
	submitted = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "agent_tasks_submitted", Help: "Total tasks submitted",
	})
	running = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "agent_tasks_running", Help: "Tasks currently in flight",
	})
	done = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "agent_tasks_done", Help: "Tasks completed successfully",
	})
	failed = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "agent_tasks_failed", Help: "Tasks that failed",
	})
	recovered = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "agent_tasks_recovered", Help: "Tasks rehydrated after restart",
	})
	retries = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "agent_llm_retries_total", Help: "Upstream LLM retries performed",
	})
	promptTokens = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "agent_llm_prompt_tokens_total", Help: "Prompt tokens consumed by upstream LLM calls",
	})
	completionTokens = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "agent_llm_completion_tokens_total", Help: "Completion tokens consumed by upstream LLM calls",
	})
	budgetExceeded = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "agent_governance_budget_exceeded_total", Help: "Tasks terminated by token or tool-call budget",
	})
	toolDenied = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "agent_governance_tool_denied_total", Help: "Tasks terminated by tool allowlist denial",
	})
	approvalRequests = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "agent_approval_requests_total", Help: "Tool calls suspended for human approval",
	})
	approvalDecisions = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "agent_approval_decisions_total", Help: "Human approval decisions, labeled by outcome",
	}, []string{"decision"})
	suspended = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "agent_tasks_suspended_total", Help: "Tasks suspended awaiting human approval",
	})
	taskDuration = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "agent_task_duration_seconds",
		Help:    "End-to-end task duration in seconds, labeled by terminal outcome",
		Buckets: []float64{0.1, 0.5, 1, 2, 5, 10, 30, 60, 120},
	}, []string{"status"})

	// 两个「当前数量」gauge 都走 scrape 时刻的实时 Collector：维护镜像计数
	// 迟早与存储状态机漂移，而漂移的积压/挂起数比没有更误导人。
	registry.MustRegister(submitted, running, done, failed, recovered,
		retries, promptTokens, completionTokens, budgetExceeded, toolDenied,
		approvalRequests, approvalDecisions, suspended, taskDuration,
		liveGaugeCollector{desc: pendingDesc, source: &pendingSource},
		liveGaugeCollector{desc: waitingApprovalDesc, source: &waitingApprovalSource})
}

// SetPendingSource 注入 pending 任务数的数据来源；传 nil 表示本进程不度量积压
// （例如 -index / -eval 子命令不跑 worker，暴露一个恒为 0 的 gauge 只会误导排障）。
func SetPendingSource(fn countSourceFunc) {
	if fn == nil {
		pendingSource.Store(nil)
		return
	}
	pendingSource.Store(&fn)
}

// SetWaitingApprovalSource 注入「挂起等人工审批」任务数的数据来源（ADR-0027）。
// 传 nil 的语义与 SetPendingSource 完全一致：不度量就不输出，避免恒为 0 的假挂起数。
func SetWaitingApprovalSource(fn countSourceFunc) {
	if fn == nil {
		waitingApprovalSource.Store(nil)
		return
	}
	waitingApprovalSource.Store(&fn)
}

// IncSubmitted 在任务创建时调用。
// 注意：它不得改动 running —— 提交的任务先进入 pending 排队，只有被 worker
// 抢占（IncClaimed）后才算「在飞」。
func IncSubmitted() { submitted.Inc() }

// IncClaimed 在 worker 抢占到任务、开始执行时调用：这是在飞 gauge 的唯一入口。
func IncClaimed() { running.Inc() }

// IncDone 任务成功完成时调用；在飞数 -1。
func IncDone() {
	done.Inc()
	running.Dec()
}

// IncFailed 任务失败时调用；在飞数 -1。
func IncFailed() {
	failed.Inc()
	running.Dec()
}

// IncRecovered 在崩溃恢复重灌 pending 任务时调用：只计独立的重启恢复计数，
// 不重复计入 submitted，也不计入 running（它们回到 pending 排队，等被抢占时
// 由 IncClaimed 计入）。
func IncRecovered(n int) {
	if n <= 0 {
		return
	}
	recovered.Add(float64(n))
}

// IncLLMRetry 在 llm 层决定退避重试时调用（由装配层经 llm.Config.OnRetry 注入）。
func IncLLMRetry() { retries.Inc() }

// AddTokens 累加一次任务消耗的 Token 数（ADR-0021）。
// 失败的调用同样计费，因此调用方应在拿到 usage 后立即累加，而不是等任务成功。
func AddTokens(prompt, completion int) {
	if prompt > 0 {
		promptTokens.Add(float64(prompt))
	}
	completionTokens.Add(float64(completion))
}

// IncBudgetExceeded 在任务因 token / 工具调用预算越界而终止时调用（ADR-0022）。
func IncBudgetExceeded() { budgetExceeded.Inc() }

// IncToolDenied 在任务因工具不在白名单而终止时调用（ADR-0022）。
func IncToolDenied() { toolDenied.Inc() }

// IncApprovalRequested 在任务因等待人工审批而挂起时调用（ADR-0027 决策 1）。
//
// 挂起即让出 worker 槽位：在飞数 -1，与 IncDone/IncFailed 严格对称。
// 若漏掉这一步，3 个待审批任务就能把 agent_tasks_running 永久钉在并发上限，
// 排障者会看到「并发打满但 CPU 空闲」的假象。
//
// 挂起数本身不在这里自增：agent_tasks_waiting_approval 由 scrape 时刻实时
// 读存储得出（见 SetWaitingApprovalSource），这里再镜像一份只会产生两套真相。
func IncApprovalRequested() {
	approvalRequests.Inc()
	suspended.Inc()
	running.Dec()
}

// IncApprovalDecision 记录一次人工决议，decision 取 "approve" | "reject"。
// 决议数 - 请求数 = 仍在等人批复的积压，是审批流是否成为瓶颈的直接信号。
func IncApprovalDecision(decision string) {
	if decision == "" {
		decision = "unknown"
	}
	approvalDecisions.WithLabelValues(decision).Inc()
}

// ObserveTaskDuration 记录一次任务端到端耗时（秒），status 取 done/failed 等终态。
func ObserveTaskDuration(status string, seconds float64) {
	if status == "" {
		status = "unknown"
	}
	taskDuration.WithLabelValues(status).Observe(seconds)
}

// Handler 返回 Prometheus 官方客户端渲染的指标端点。
func Handler() http.Handler {
	return promhttp.HandlerFor(registry, promhttp.HandlerOpts{})
}

// liveGaugeCollector 把一个装配层注入的计数回调包成 Prometheus Collector：
// source 未装配时完全不输出该指标；source 报错时输出 -1（未知），
// 既让告警可写，又不让整页 scrape 500 丢掉其余信号。
type liveGaugeCollector struct {
	desc   *prometheus.Desc
	source *atomic.Pointer[countSourceFunc]
}

var (
	pendingDesc = prometheus.NewDesc(
		"agent_tasks_pending", "Tasks waiting in the queue", nil, nil,
	)
	waitingApprovalDesc = prometheus.NewDesc(
		"agent_tasks_waiting_approval", "Tasks currently waiting for human approval", nil, nil,
	)
)

func (c liveGaugeCollector) Describe(ch chan<- *prometheus.Desc) { ch <- c.desc }

func (c liveGaugeCollector) Collect(ch chan<- prometheus.Metric) {
	fn := c.source.Load()
	if fn == nil {
		return
	}
	// promhttp 不把 Request.Context 传给 Collector；用短超时兜底，避免
	// 存储故障时 scrape 线程被长时间占住。
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	val := -1.0
	if n, err := (*fn)(ctx); err == nil {
		val = float64(n)
	}
	ch <- prometheus.MustNewConstMetric(c.desc, prometheus.GaugeValue, val)
}
