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
}

// RunWithOptions 使用可选参数执行认知循环。
func RunWithOptions(ctx context.Context, c Chatter, prompt string, reg *tool.Registry, onStep func(TraceStep), opts RunOptions) (string, error) {
	var tools []llm.Tool
	if reg != nil {
		tools = reg.Specs()
	}

	// retried 按工具调用 ID 去重：同一个 tc.ID 最多重试一次，
	// 否则模型重复同一调用会把一次瞬时故障放大成重试风暴。
	retried := make(map[string]bool)

	// execWithRetry 执行工具调用；遇到可重试错误时按 tc.ID 去重后重试一次，
	// 退避用 ctx 感知定时器（ctx 取消则放弃重试，错误照常分类上报）。
	// 抽成闭包是为了让下面的循环体保持 guard clause 式平铺。
	execWithRetry := func(tc llm.ToolCall) (string, error) {
		if reg == nil {
			return "error: no tool registry", nil
		}
		res, err := reg.ExecuteErr(ctx, tc)
		if err == nil || !isRetryable(err) || retried[tc.ID] {
			return res, err
		}
		retried[tc.ID] = true
		if !waitBackoff(ctx, retryBackoff) {
			return res, err
		}
		return reg.ExecuteErr(ctx, tc)
	}

	var turns []llm.Message
	if len(opts.HistoryMessages) > 0 {
		turns = make([]llm.Message, len(opts.HistoryMessages))
		copy(turns, opts.HistoryMessages)
	} else if opts.SystemPrompt != "" {
		turns = []llm.Message{
			{Role: "system", Content: opts.SystemPrompt},
			{Role: "user", Content: prompt},
		}
	} else {
		turns = []llm.Message{{Role: "user", Content: prompt}}
	}

	step := 0
	// 治理状态只在本轮循环内累计：token 用 API 实测 usage（软边界），
	// 工具调用数按逻辑调用计（重试不额外计数，避免瞬时故障被当成超限）。
	totalTokens := 0
	toolCalls := 0
	maxSteps := opts.Limits.maxSteps()
	emit := func(kind, toolName, detail, callID string) {
		if onStep != nil {
			onStep(TraceStep{
				Step:   step,
				Kind:   kind,
				Tool:   toolName,
				Detail: detail,
				CallID: callID,
			})
		}
	}

	for ; step < maxSteps; step++ {
		var (
			resp *llm.AssistantTurn
			err  error
		)
		// 调用前先做保守准入：用当前消息估算下一轮 prompt，避免大 prompt
		// 第一次调用就把预算烧穿。usage 返回后再用实测值结算。
		if opts.Limits.MaxTokens > 0 {
			projected := totalTokens + EstimateTokens(turns, 0.5)
			if projected > opts.Limits.MaxTokens {
				emit(KindError, "", "budget exceeded: tokens", "")
				return "", fmt.Errorf("%w: projected tokens %d/%d", ErrBudgetExceeded, projected, opts.Limits.MaxTokens)
			}
		}
		// 若 Chatter 支持流式增量推断且调用方注入了 OnDelta 回调，
		// 则走流式推断以实时广播逐字增量；否则平滑回退到标准全量调用。
		if sc, ok := c.(llm.StreamingChatter); ok && opts.OnDelta != nil {
			resp, err = sc.ChatWithToolsStream(ctx, turns, tools, func(delta string) {
				opts.OnDelta(step, delta)
			})
		} else {
			resp, err = c.ChatWithTools(ctx, turns, tools)
		}
		if err != nil {
			emit(KindError, "", "upstream error", "")
			return "", err
		}
		if resp == nil {
			emit(KindError, "", "upstream error", "")
			return "", errors.New("nil response from chatter")
		}

		if opts.OnUsage != nil && (resp.Usage.PromptTokens > 0 || resp.Usage.CompletionTokens > 0 || resp.Usage.TotalTokens > 0) {
			opts.OnUsage(resp.Usage)
		}
		// token 预算在每步返回后结算：优先 API 实测 usage；上游不返回 usage
		// 时用本轮 prompt 估算兜底，避免预算静默变成 no-op。
		used := usageTokens(resp.Usage.PromptTokens, resp.Usage.CompletionTokens, resp.Usage.TotalTokens)
		if used == 0 {
			used = EstimateTokens(turns, 0.5)
		}
		totalTokens += used
		if err := opts.Limits.checkTokens(totalTokens); err != nil {
			emit(KindError, "", "budget exceeded: tokens", "")
			return "", err
		}

		if resp.Content != "" {
			emit(KindThink, "", resp.Content, "")
		}

		if len(resp.ToolCalls) == 0 {
			emit(KindFinal, "", resp.Content, "")
			return resp.Content, nil
		}

		turns = append(turns, llm.Message{
			Role:      "assistant",
			Content:   resp.Content,
			ToolCalls: resp.ToolCalls,
		})
		for _, tc := range resp.ToolCalls {
			// 白名单先于执行：被提示注入的模型会换工具重试，因此越权调用
			// 直接终止而不是把错误喂回模型「自纠」（ADR-0022 决策 5）。
			if !opts.Limits.allowsTool(tc.Function.Name) {
				emit(KindError, tc.Function.Name, "tool not allowed", tc.ID)
				return "", fmt.Errorf("%w: %s", ErrToolNotAllowed, tc.Function.Name)
			}
			toolCalls++
			if err := opts.Limits.checkToolCalls(toolCalls); err != nil {
				emit(KindError, tc.Function.Name, "budget exceeded: tool calls", tc.ID)
				return "", err
			}
			emit(KindToolCall, tc.Function.Name, tc.Function.Arguments, tc.ID)

			res, err := execWithRetry(tc)
			if err != nil {
				// 工具错误若实现 TerminalClassifier，保留脱敏终态并终止任务；
				// 否则只把粗分类写进 trace，错误串喂回模型自纠。
				var term tool.TerminalClassifier
				if errors.As(err, &term) && term.TerminalStatus() != "" {
					emit(KindError, tc.Function.Name, term.TerminalStatus(), tc.ID)
					return "", err
				}
				emit(KindError, tc.Function.Name, toolErrorClass(err), tc.ID)
				res = "error: " + err.Error()
			} else {
				emit(KindToolResult, tc.Function.Name, res, tc.ID)
			}

			turns = append(turns, llm.Message{
				Role:       "tool",
				Content:    res,
				ToolCallID: tc.ID,
			})
		}
	}

	// 合成终止事件不是一次新的 LLM 调用：把 step 退回最后一轮，
	// 否则 max(Step)+1 会把步数多算 1。
	if step > 0 {
		step--
	}
	emit(KindError, "", "max steps exceeded", "")
	return "", errors.New("agent exceeded max steps")
}

// Run 执行 think -> tool_call -> tool_result 的多步认知循环，直到模型给出终态文本或步数耗尽。
func Run(ctx context.Context, c Chatter, prompt string, reg *tool.Registry, onStep func(TraceStep)) (string, error) {
	return RunWithOptions(ctx, c, prompt, reg, onStep, RunOptions{})
}
