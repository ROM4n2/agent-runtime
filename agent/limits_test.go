package agent

import (
	"agent-runtime/agent/tool"
	"agent-runtime/llm"
	"context"
	"errors"
	"strings"
	"testing"
)

// TestRun_TokenBudgetPreCheck 验证大 prompt 在发往上游之前就被拒绝，
// 而不是先付费一次再报错。
func TestRun_TokenBudgetPreCheck(t *testing.T) {
	fc := &fakeChatter{turns: []*llm.AssistantTurn{{Content: "should not be called"}}}
	_, err := RunWithOptions(context.Background(), fc, strings.Repeat("x", 100), tool.NewRegistry(), nil,
		RunOptions{Limits: Limits{MaxTokens: 1}})
	if !errors.Is(err, ErrBudgetExceeded) {
		t.Fatalf("expected ErrBudgetExceeded, got %v", err)
	}
	if fc.i != 0 {
		t.Fatalf("upstream must not be called, got %d calls", fc.i)
	}
}

// TestRun_TokenBudgetExceeded 验证 token 预算在步进返回后生效：
// 本轮调用已发生（软边界），但下一个模型步进绝不允许再发起。
func TestRun_TokenBudgetExceeded(t *testing.T) {
	fc := &fakeChatter{turns: []*llm.AssistantTurn{
		{Content: "expensive answer", Usage: llm.Usage{PromptTokens: 80, CompletionTokens: 40}},
	}}
	var steps []TraceStep
	_, err := RunWithOptions(context.Background(), fc, "q", tool.NewRegistry(), func(s TraceStep) {
		steps = append(steps, s)
	}, RunOptions{Limits: Limits{MaxTokens: 100}})

	if !errors.Is(err, ErrBudgetExceeded) {
		t.Fatalf("expected ErrBudgetExceeded, got %v", err)
	}
	if !strings.Contains(err.Error(), "tokens 120/100") {
		t.Fatalf("error should carry used/limit, got %q", err.Error())
	}
	errSteps := findSteps(steps, KindError)
	if len(errSteps) != 1 || errSteps[0].Detail != "budget exceeded: tokens" {
		t.Fatalf("expected one budget error step, got %+v", errSteps)
	}
}

// TestRun_TokenBudgetWithin 验证边界内不误杀：恰好等于上限仍放行。
func TestRun_TokenBudgetWithin(t *testing.T) {
	fc := &fakeChatter{turns: []*llm.AssistantTurn{
		{Content: "ok", Usage: llm.Usage{PromptTokens: 60, CompletionTokens: 40}},
	}}
	res, err := RunWithOptions(context.Background(), fc, "q", tool.NewRegistry(), nil,
		RunOptions{Limits: Limits{MaxTokens: 100}})
	if err != nil {
		t.Fatalf("expected success, got %v", err)
	}
	if res != "ok" {
		t.Fatalf("unexpected result %q", res)
	}
}

// TestRun_ToolCallBudgetExceeded 验证第 N+1 次工具调用在执行前被拦截：
// 工具真实调用次数必须停在预算内，而不是「执行完再报错」。
func TestRun_ToolCallBudgetExceeded(t *testing.T) {
	ft := &flakyTool{name: "flaky"}
	reg := tool.NewRegistry()
	reg.Register(ft)

	twoCalls := &llm.AssistantTurn{
		Content: "two calls",
		ToolCalls: []llm.ToolCall{
			{ID: "c1", Type: "function", Function: llm.ToolCallFn{Name: "flaky", Arguments: `{}`}},
			{ID: "c2", Type: "function", Function: llm.ToolCallFn{Name: "flaky", Arguments: `{}`}},
		},
	}
	fc := &fakeChatter{turns: []*llm.AssistantTurn{twoCalls}}

	_, err := RunWithOptions(context.Background(), fc, "q", reg, nil,
		RunOptions{Limits: Limits{MaxToolCalls: 1}})
	if !errors.Is(err, ErrBudgetExceeded) {
		t.Fatalf("expected ErrBudgetExceeded, got %v", err)
	}
	if ft.calls != 1 {
		t.Fatalf("tool should be executed exactly once, got %d", ft.calls)
	}
}

// TestRun_ToolNotAllowed 验证白名单是硬边界：越权工具既不执行，
// 也不把错误喂回模型（避免模型换工具继续试探）。
func TestRun_ToolNotAllowed(t *testing.T) {
	ft := &flakyTool{name: "flaky"}
	reg := tool.NewRegistry()
	reg.Register(ft)

	fc := &fakeChatter{turns: []*llm.AssistantTurn{toolCallTurn("c1", "flaky", `{}`)}}
	var steps []TraceStep
	_, err := RunWithOptions(context.Background(), fc, "q", reg, func(s TraceStep) {
		steps = append(steps, s)
	}, RunOptions{Limits: Limits{AllowedTools: []string{"calculate"}}})

	if !errors.Is(err, ErrToolNotAllowed) {
		t.Fatalf("expected ErrToolNotAllowed, got %v", err)
	}
	if ft.calls != 0 {
		t.Fatalf("denied tool must not execute, got %d calls", ft.calls)
	}
	errSteps := findSteps(steps, KindError)
	if len(errSteps) != 1 || errSteps[0].Detail != "tool not allowed" {
		t.Fatalf("expected one tool-not-allowed step, got %+v", errSteps)
	}
}

// TestRun_MaxStepsLimitOverride 验证 Limits.MaxSteps 覆盖默认上限，
// 且终止错误仍保持 worker 可识别的 "max steps" 文案。
func TestRun_MaxStepsLimitOverride(t *testing.T) {
	ft := &flakyTool{name: "flaky"}
	reg := tool.NewRegistry()
	reg.Register(ft)
	fc := &fakeChatter{turns: []*llm.AssistantTurn{
		toolCallTurn("c1", "flaky", `{}`),
		toolCallTurn("c2", "flaky", `{}`),
	}}

	_, err := RunWithOptions(context.Background(), fc, "q", reg, nil, RunOptions{Limits: Limits{MaxSteps: 1}})
	if err == nil || !strings.Contains(err.Error(), "max steps") {
		t.Fatalf("expected max steps error, got %v", err)
	}
	if ft.calls != 1 {
		t.Fatalf("expected exactly one tool execution, got %d", ft.calls)
	}
}

// TestUsageTokens 覆盖 three-field 折算口径。
func TestUsageTokens(t *testing.T) {
	cases := []struct {
		prompt, completion, total, want int
	}{
		{10, 5, 15, 15},
		{0, 0, 42, 42}, // 只有 total 的兼容端点
		{0, 0, 0, 0},
	}
	for _, c := range cases {
		if got := usageTokens(c.prompt, c.completion, c.total); got != c.want {
			t.Errorf("usageTokens(%d,%d,%d)=%d, want %d", c.prompt, c.completion, c.total, got, c.want)
		}
	}
}
