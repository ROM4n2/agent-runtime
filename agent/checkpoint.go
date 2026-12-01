package agent

// 本文件承载 P13 的步骤级断点、人工审批契约与续跑逻辑（ADR-0027 决策 2/3/4）。
//
// 为什么断点类型定义在 agent 而不是 store：architecture_test.go 里 store 的
// 允许内部依赖集为空（叶子包），一旦为了复用 llm.Message 而让 store import llm，
// 单向 DAG 就破了。store 只存透明字符串，编解码责任在 worker/checkpoint.go。

import (
	"agent-runtime/agent/tool"
	"agent-runtime/llm"
	"errors"
	"fmt"
	"strings"
)

// ErrApprovalRejected 表示人工拒绝且调用方要求直接中止（AbortOnReject）。
// worker 用 errors.Is 把它映射成粗粒度终态 "approval rejected"。
var ErrApprovalRejected = errors.New("agent: tool call rejected by user")

// Checkpoint 是一次步骤级断点的完整快照：它必须能让续跑精确回到
// 「上一轮已执行的部分工具 + 尚未执行的剩余调用」这一刻，否则就会重跑工具。
type Checkpoint struct {
	Step         int            `json:"step"`
	Turns        []llm.Message  `json:"turns"`
	TotalTokens  int            `json:"total_tokens"`
	ToolCalls    int            `json:"tool_calls"`
	PendingCalls []llm.ToolCall `json:"pending_calls,omitempty"`
}

// ApprovalDecision 是人工审批结论。
//
// AbortOnReject 默认 false：延续本仓 Errors-As-Messages 哲学（ADR-0013），
// 拒绝结果作为 tool 消息喂回模型，让它改用只读方案或向用户说明原因；
// true 才直接中止任务。
type ApprovalDecision struct {
	CallID        string `json:"call_id"`
	Approved      bool   `json:"approved"`
	Reason        string `json:"reason,omitempty"`
	AbortOnReject bool   `json:"abort_on_reject,omitempty"`
}

// ApprovalRequiredError 是「需要人工审批」的控制流信号：它不是失败，
// 而是要求调度层把任务挂起为 waiting_approval 并落盘 Checkpoint。
type ApprovalRequiredError struct {
	CallID     string
	ToolName   string
	Arguments  string
	Checkpoint Checkpoint
}

// Error 只输出调用标识与工具名，绝不内联工具参数：
// 该错误会进日志与错误链，参数可能携带用户隐私或令牌。
func (e *ApprovalRequiredError) Error() string {
	return fmt.Sprintf("agent: approval required for tool %s (call %s)", e.ToolName, e.CallID)
}

// requiresApproval 判定一次调用是否必须人工审批（ADR-0027 决策 2 的双轨制）：
// 工具自身声明的风险优先，配置名单兜底覆盖任意内置或外部 MCP 工具。
func requiresApproval(reg *tool.Registry, tc llm.ToolCall, forced map[string]bool) bool {
	if forced[tc.Function.Name] {
		return true
	}
	if reg == nil {
		return false
	}
	t, ok := reg.Get(tc.Function.Name)
	if !ok {
		return false
	}
	ac, ok := t.(tool.ApprovalClassifier)
	return ok && ac.RequiresApproval()
}

// restoreFromCheckpoint 接续断点状态，并消费上一轮尚未执行的调用。
// 返回后续跑已完成那一轮，step 推进到下一轮再进入 LLM 循环。
func (r *runner) restoreFromCheckpoint() error {
	cp := r.opts.InitialCheckpoint
	if cp == nil {
		return nil
	}
	r.step = cp.Step
	r.totalTokens = cp.TotalTokens
	r.toolCalls = cp.ToolCalls
	if len(cp.Turns) > 0 {
		// 断点消息流是权威副本：重新用会话历史组装会丢掉已执行工具的结果。
		r.turns = cp.Turns
	}
	if len(cp.PendingCalls) == 0 {
		return nil
	}
	r.pending = cp.PendingCalls
	if err := r.resumePending(); err != nil {
		return err
	}
	// 回调的 Step 表示「下一轮」，与主循环里一轮完成后的口径一致；
	// 因此必须先回调再自增，否则步数会多算 1。
	r.notifyCheckpoint()
	r.step++
	return nil
}

// resumePending 消费断点里的待执行调用：首个调用按人工决定处理，
// 其余仍逐个走白名单与审批检查——一轮可以有多个高危工具，不能只拦第一个。
func (r *runner) resumePending() error {
	calls := r.pending
	r.pending = nil
	if len(calls) == 0 {
		return nil
	}

	if dec := r.opts.Decision; dec != nil && (dec.CallID == "" || dec.CallID == calls[0].ID) {
		tc := calls[0]
		if dec.Approved {
			// 已获批准：本条不再二次拦截，执行完继续处理剩余调用。
			r.approved[tc.ID] = true
		} else {
			if dec.AbortOnReject {
				r.emit(KindError, tc.Function.Name, "approval rejected", tc.ID)
				return fmt.Errorf("%w: %s", ErrApprovalRejected, tc.Function.Name)
			}
			r.appendRejection(tc, dec.Reason)
			calls = calls[1:]
		}
	}
	return r.execCalls(calls)
}

// appendRejection 把拒绝结果作为 tool 消息喂回模型（Errors-As-Messages）。
func (r *runner) appendRejection(tc llm.ToolCall, reason string) {
	msg := "error: tool call rejected by user"
	if reason = strings.TrimSpace(reason); reason != "" {
		msg += ": " + reason
	}
	r.turns = append(r.turns, llm.Message{Role: "tool", Content: msg, ToolCallID: tc.ID})
	r.emit(KindToolResult, tc.Function.Name, "approval rejected", tc.ID)
}

// execCalls 顺序执行一轮内的工具调用。命中审批时返回 *ApprovalRequiredError，
// 其 Checkpoint.PendingCalls 从本次调用起截断——已执行完的工具不会出现在里面。
func (r *runner) execCalls(calls []llm.ToolCall) error {
	for i, tc := range calls {
		// 白名单先于审批：被提示注入的模型会换工具重试，越权调用直接终止，
		// 不进入人工审批队列（否则注入者可以刷爆审批流，ADR-0022 决策 5）。
		if !r.opts.Limits.allowsTool(tc.Function.Name) {
			r.emit(KindError, tc.Function.Name, "tool not allowed", tc.ID)
			return fmt.Errorf("%w: %s", ErrToolNotAllowed, tc.Function.Name)
		}
		if err := r.awaitApproval(tc, calls[i:]); err != nil {
			return err
		}
		r.toolCalls++
		if err := r.opts.Limits.checkToolCalls(r.toolCalls); err != nil {
			r.emit(KindError, tc.Function.Name, "budget exceeded: tool calls", tc.ID)
			return err
		}
		r.emit(KindToolCall, tc.Function.Name, tc.Function.Arguments, tc.ID)

		res, err := r.execWithRetry(tc)
		if err != nil {
			// 工具错误若实现 TerminalClassifier，保留脱敏终态并终止任务；
			// 否则只把粗分类写进 trace，错误串喂回模型自纠。
			var term tool.TerminalClassifier
			if errors.As(err, &term) && term.TerminalStatus() != "" {
				r.emit(KindError, tc.Function.Name, term.TerminalStatus(), tc.ID)
				return err
			}
			r.emit(KindError, tc.Function.Name, toolErrorClass(err), tc.ID)
			res = "error: " + err.Error()
		} else {
			r.emit(KindToolResult, tc.Function.Name, res, tc.ID)
		}
		r.turns = append(r.turns, llm.Message{Role: "tool", Content: res, ToolCallID: tc.ID})
	}
	return nil
}

// awaitApproval 在真正执行前拦截高危工具；需要审批时立刻返回携带断点的错误，
// 由 worker 落盘并让出 worker 槽位（绝不在这里阻塞等人工）。
func (r *runner) awaitApproval(tc llm.ToolCall, remaining []llm.ToolCall) error {
	if r.approved[tc.ID] || !requiresApproval(r.reg, tc, r.opts.ApprovalTools) {
		return nil
	}
	r.emit(KindApprovalRequired, tc.Function.Name, tc.Function.Arguments, tc.ID)
	return &ApprovalRequiredError{
		CallID:     tc.ID,
		ToolName:   tc.Function.Name,
		Arguments:  tc.Function.Arguments,
		Checkpoint: r.snapshot(remaining),
	}
}

// snapshot 生成深拷贝断点。Turns/PendingCalls 必须复制：循环会继续 append，
// 浅拷贝（共享底层数组）会让已经交付出去的断点随执行过程漂移。
func (r *runner) snapshot(pending []llm.ToolCall) Checkpoint {
	cp := Checkpoint{Step: r.step, TotalTokens: r.totalTokens, ToolCalls: r.toolCalls}
	cp.Turns = append([]llm.Message(nil), r.turns...)
	if len(pending) > 0 {
		cp.PendingCalls = append([]llm.ToolCall(nil), pending...)
	}
	return cp
}

// notifyCheckpoint 在一轮工具全部执行完成后回调，Step 指向下一轮。
// 挂起路径不调用它：否则会用「无待执行调用」的断点覆盖掉真正的待审批现场。
func (r *runner) notifyCheckpoint() {
	if r.opts.OnCheckpoint == nil {
		return
	}
	cp := r.snapshot(nil)
	cp.Step = r.step + 1
	r.opts.OnCheckpoint(cp)
}
