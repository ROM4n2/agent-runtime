package agent

import (
	"agent-runtime/agent/tool"
	"agent-runtime/llm"
	"context"
	"errors"
	"fmt"
	"time"
)

// Chatter 抽象支持工具调用的 LLM 对话能力。
type Chatter interface {
	ChatWithTools(ctx context.Context, msgs []llm.Message, tools []llm.Tool) (*llm.AssistantTurn, error)
}

// MaxAgentSteps 限制 agent 单轮任务的工具调用轮数，防止模型陷入无限工具循环。
const MaxAgentSteps = 5

// retryBackoff 是可重试工具错误首次重试前的退避间隔。退避阶梯的下一档是 400ms，
// 但当前策略是「按 tc.ID 去重后只重试一次」，故只用到第一档。
const retryBackoff = 200 * time.Millisecond

// isRetryable 判断错误是否值得重试一次：仅当错误显式实现 tool.RetryableError
// 且 Retryable() 返回 true。未实现的错误一律 permanent——宁可少重试，
// 也不把确定性故障放大成重试风暴。
func isRetryable(err error) bool {
	var re tool.RetryableError
	return errors.As(err, &re) && re.Retryable()
}

// toolErrorClass 把工具错误映射成 trace 用的粗分类。
// 红线：trace 的 KindError detail 只存粗分类；错误全文只喂回模型供其自纠，
// 不进 trace（agent 包不打日志，脱敏责任在 trace 出口这一层）。
func toolErrorClass(err error) string {
	if isRetryable(err) {
		return "tool error: retryable"
	}
	return "tool error: permanent"
}

// waitBackoff 用 ctx 感知定时器等待 d：ctx 取消（用户取消 / 任务超时 / 停机）时
// 立即返回 false。禁止裸 time.Sleep——那会让取消语义无法穿透到工具重试路径。
func waitBackoff(ctx context.Context, d time.Duration) bool {
	select {
	case <-time.After(d):
		return true
	case <-ctx.Done():
		return false
	}
}

// RunOptions 控制 Agent 运行的可选参数。
type RunOptions struct {
	SystemPrompt    string
	HistoryMessages []llm.Message
	OnUsage         func(llm.Usage)
	OnDelta         func(step int, text string)
	// Limits 是单任务运行时治理参数（ADR-0022）：零值不额外限制。
	Limits Limits
	// InitialCheckpoint 非空表示从步骤级断点续跑（ADR-0027 决策 3）：
	// Step/Turns/TotalTokens/ToolCalls 恢复治理与上下文状态，
	// PendingCalls 是上一轮尚未执行的调用（首元素通常就是待审批的那一个）。
	InitialCheckpoint *Checkpoint
	// Decision 是人工审批结论；仅在 InitialCheckpoint 非空时有意义。
	Decision *ApprovalDecision
	// OnCheckpoint 在每轮工具执行完成后回调，供 worker 落盘断点。
	OnCheckpoint func(Checkpoint)
	// ApprovalTools 是配置层强制要求审批的工具名集合（ADR-0027 决策 2 的兜底轨道）。
	ApprovalTools map[string]bool
}

// runner 聚合一次运行的循环状态。它独立于 RunWithOptions 存在的理由：
// 断点续跑要把 step/turns/token/调用计数整体接续，散落的局部变量无法表达；
// 且审批与续跑逻辑必须与 LLM 轮次循环解耦，否则 engine.go 会突破行数预算。
type runner struct {
	ctx     context.Context
	chatter Chatter
	reg     *tool.Registry
	tools   []llm.Tool
	onStep  func(TraceStep)
	opts    RunOptions
	// turns 是喂回上游的消息流，也是断点快照的主体。
	turns       []llm.Message
	pending     []llm.ToolCall
	step        int
	totalTokens int
	toolCalls   int
	maxSteps    int
	// retried 按工具调用 ID 去重：同一个 tc.ID 最多重试一次，
	// 否则模型重复同一调用会把一次瞬时故障放大成重试风暴。
	retried map[string]bool
	// approved 记录续跑时已获人工批准、不再二次拦截的调用 ID。
	approved map[string]bool
}

// newRunner 装配一次运行所需的状态，并按对话历史规则构造初始消息流。
func newRunner(ctx context.Context, c Chatter, prompt string, reg *tool.Registry, onStep func(TraceStep), opts RunOptions) *runner {
	var specs []llm.Tool
	if reg != nil {
		specs = reg.Specs()
	}
	return &runner{
		ctx:      ctx,
		chatter:  c,
		reg:      reg,
		tools:    specs,
		onStep:   onStep,
		opts:     opts,
		turns:    initialTurns(prompt, opts),
		maxSteps: opts.Limits.maxSteps(),
		retried:  make(map[string]bool),
		approved: make(map[string]bool),
	}
}

// initialTurns 按既有装配规则构造消息流：有历史用历史，
// 否则 system+user，再退化为裸 user（保持与 P1 起的上下文契约一致）。
func initialTurns(prompt string, opts RunOptions) []llm.Message {
	if len(opts.HistoryMessages) > 0 {
		turns := make([]llm.Message, len(opts.HistoryMessages))
		copy(turns, opts.HistoryMessages)
		return turns
	}
	if opts.SystemPrompt != "" {
		return []llm.Message{
			{Role: "system", Content: opts.SystemPrompt},
			{Role: "user", Content: prompt},
		}
	}
	return []llm.Message{{Role: "user", Content: prompt}}
}

// emit 上报一条 trace 步骤。
func (r *runner) emit(kind, toolName, detail, callID string) {
	if r.onStep == nil {
		return
	}
	r.onStep(TraceStep{Step: r.step, Kind: kind, Tool: toolName, Detail: detail, CallID: callID})
}

// checkProjectedBudget 在调用前做保守准入：用当前消息估算下一轮 prompt，
// 避免大 prompt 第一次调用就把预算烧穿。usage 返回后再用实测值结算。
func (r *runner) checkProjectedBudget() error {
	if r.opts.Limits.MaxTokens <= 0 {
		return nil
	}
	projected := r.totalTokens + EstimateTokens(r.turns, 0.5)
	if projected <= r.opts.Limits.MaxTokens {
		return nil
	}
	r.emit(KindError, "", "budget exceeded: tokens", "")
	return fmt.Errorf("%w: projected tokens %d/%d", ErrBudgetExceeded, projected, r.opts.Limits.MaxTokens)
}

// chat 发起一次上游调用：若 Chatter 支持流式增量且注入了 OnDelta，
// 走流式推断以实时广播逐字增量；否则平滑回退到标准全量调用。
func (r *runner) chat() (*llm.AssistantTurn, error) {
	if sc, ok := r.chatter.(llm.StreamingChatter); ok && r.opts.OnDelta != nil {
		return sc.ChatWithToolsStream(r.ctx, r.turns, r.tools, func(delta string) {
			r.opts.OnDelta(r.step, delta)
		})
	}
	return r.chatter.ChatWithTools(r.ctx, r.turns, r.tools)
}

// accountUsage 结算本轮用量并校验 token 预算：优先 API 实测 usage，
// 上游不返回 usage 时用本轮 prompt 估算兜底，避免预算静默变成 no-op。
func (r *runner) accountUsage(resp *llm.AssistantTurn) error {
	if r.opts.OnUsage != nil && (resp.Usage.PromptTokens > 0 || resp.Usage.CompletionTokens > 0 || resp.Usage.TotalTokens > 0) {
		r.opts.OnUsage(resp.Usage)
	}
	used := usageTokens(resp.Usage.PromptTokens, resp.Usage.CompletionTokens, resp.Usage.TotalTokens)
	if used == 0 {
		used = EstimateTokens(r.turns, 0.5)
	}
	r.totalTokens += used
	if err := r.opts.Limits.checkTokens(r.totalTokens); err != nil {
		r.emit(KindError, "", "budget exceeded: tokens", "")
		return err
	}
	return nil
}

// execWithRetry 执行工具调用；遇到可重试错误时按 tc.ID 去重后重试一次，
// 退避用 ctx 感知定时器（ctx 取消则放弃重试，错误照常分类上报）。
func (r *runner) execWithRetry(tc llm.ToolCall) (string, error) {
	if r.reg == nil {
		return "error: no tool registry", nil
	}
	res, err := r.reg.ExecuteErr(r.ctx, tc)
	if err == nil || !isRetryable(err) || r.retried[tc.ID] {
		return res, err
	}
	r.retried[tc.ID] = true
	if !waitBackoff(r.ctx, retryBackoff) {
		return res, err
	}
	return r.reg.ExecuteErr(r.ctx, tc)
}

// RunWithOptions 使用可选参数执行认知循环。
func RunWithOptions(ctx context.Context, c Chatter, prompt string, reg *tool.Registry, onStep func(TraceStep), opts RunOptions) (string, error) {
	r := newRunner(ctx, c, prompt, reg, onStep, opts)
	// 断点续跑：先补齐上一轮尚未执行的调用（含人工审批结论），
	// 完成后 step 推进到下一轮再发起 LLM 调用。已执行过的工具绝不重跑。
	if err := r.restoreFromCheckpoint(); err != nil {
		return "", err
	}

	for ; r.step < r.maxSteps; r.step++ {
		if err := r.checkProjectedBudget(); err != nil {
			return "", err
		}
		resp, err := r.chat()
		if err != nil {
			r.emit(KindError, "", "upstream error", "")
			return "", err
		}
		if resp == nil {
			r.emit(KindError, "", "upstream error", "")
			return "", errors.New("nil response from chatter")
		}
		if err := r.accountUsage(resp); err != nil {
			return "", err
		}
		if resp.Content != "" {
			r.emit(KindThink, "", resp.Content, "")
		}
		if len(resp.ToolCalls) == 0 {
			r.emit(KindFinal, "", resp.Content, "")
			return resp.Content, nil
		}

		r.turns = append(r.turns, llm.Message{
			Role:      "assistant",
			Content:   resp.Content,
			ToolCalls: resp.ToolCalls,
		})
		if err := r.execCalls(resp.ToolCalls); err != nil {
			return "", err
		}
		r.notifyCheckpoint()
	}

	// 合成终止事件不是一次新的 LLM 调用：把 step 退回最后一轮，
	// 否则 max(Step)+1 会把步数多算 1。
	if r.step > 0 {
		r.step--
	}
	r.emit(KindError, "", "max steps exceeded", "")
	return "", errors.New("agent exceeded max steps")
}

// Run 执行 think -> tool_call -> tool_result 的多步认知循环，直到模型给出终态文本或步数耗尽。
func Run(ctx context.Context, c Chatter, prompt string, reg *tool.Registry, onStep func(TraceStep)) (string, error) {
	return RunWithOptions(ctx, c, prompt, reg, onStep, RunOptions{})
}
