package worker

import (
	"agent-runtime/agent"
	"agent-runtime/agent/tool"
	"agent-runtime/metrics"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
)

// terminalDecision 是任务失败时写入 store 的终态裁决（ADR-0022）。
// Governance 非空表示这次终止由治理规则触发，调用方据此计数并记审计日志；
// Err 只携带粗分类，错误全文（可能含上游响应体）绝不进入会被序列化的 Task。
type terminalDecision struct {
	Err        error
	Governance string // "" | "budget_exceeded" | "tool_not_allowed"
}

// classifyTerminal 把 agent.Run 的错误映射成任务级终态。
// 顺序即归因优先级：context cause 先于错误类型（取消/超时是更强的事实），
// 治理错误先于字符串匹配（max steps 是症状，预算越界是根因）。
func classifyTerminal(taskCtx context.Context, err error) terminalDecision {
	cause := context.Cause(taskCtx)
	var userCancel *userCancelCause
	var tc tool.TerminalClassifier
	var termErr error

	switch {
	case errors.As(cause, &userCancel):
		// 主动抢占：保留用户给的 reason，但由服务端统一前缀，
		// 不让调用方伪造任意错误文案。
		termErr = fmt.Errorf("canceled: %s", userCancel.reason)
	case errors.Is(taskCtx.Err(), context.DeadlineExceeded):
		termErr = errors.New("task timeout")
	case errors.Is(taskCtx.Err(), context.Canceled):
		termErr = errors.New("server shutdown")
	case errors.Is(err, agent.ErrBudgetExceeded):
		return terminalDecision{Err: errors.New("budget exceeded"), Governance: "budget_exceeded"}
	case errors.Is(err, agent.ErrToolNotAllowed):
		return terminalDecision{Err: errors.New("tool not allowed"), Governance: "tool_not_allowed"}
	case errors.Is(err, agent.ErrApprovalRejected):
		// 人工拒绝且要求中止（ADR-0027 决策 4）：对外只留粗粒度分类，
		// 审批理由不进 Task（它可能含审批人备注等内部上下文）。
		termErr = errors.New("approval rejected")
	case strings.Contains(err.Error(), "max steps"):
		termErr = errors.New("max steps exceeded")
	case errors.As(err, &tc) && tc.TerminalStatus() != "":
		// 工具错误通过 TerminalClassifier 暴露脱敏终态文案（如 "index missing"），
		// 避免 worker 反向依赖具体工具包（ADR-0013 / ADR-0017），同时确保非空才覆盖。
		termErr = errors.New(tc.TerminalStatus())
	default:
		termErr = errors.New("upstream error")
	}
	return terminalDecision{Err: termErr}
}

// recordGovernance 是治理终止的唯一副作用出口：进程指标 + 结构化审计。
// detail 只含预算数字或工具名（agent.Limits 的错误串），不含工具参数/返回内容。
func recordGovernance(taskID, decision string, err error) {
	switch decision {
	case "budget_exceeded":
		metrics.IncBudgetExceeded()
	case "tool_not_allowed":
		metrics.IncToolDenied()
	}
	slog.Warn("worker: governance terminated task",
		"task_id", taskID, "decision", decision, "detail", err.Error())
}
