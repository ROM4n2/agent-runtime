package agent

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"agent-runtime/agent/tool"
	"agent-runtime/llm"
)

type terminalToolError struct{}

func (terminalToolError) Error() string          { return "secret path /tmp/index.db missing" }
func (terminalToolError) TerminalStatus() string { return "index missing" }

type terminalTool struct{}

func (terminalTool) Spec() llm.Tool {
	return llm.Tool{Type: "function", Function: llm.FunctionSpec{Name: "index", Parameters: map[string]any{"type": "object"}}}
}

func (terminalTool) Execute(context.Context, json.RawMessage) (string, error) {
	return "", terminalToolError{}
}

// TestRun_TerminalToolErrorStops 验证 TerminalClassifier 不会被当作可自纠错误喂回模型：
// 保留脱敏终态、终止循环，且错误全文不进入 trace。
func TestRun_TerminalToolErrorStops(t *testing.T) {
	reg := tool.NewRegistry()
	reg.Register(terminalTool{})
	fc := &fakeChatter{turns: []*llm.AssistantTurn{{
		ToolCalls: []llm.ToolCall{{ID: "c1", Type: "function", Function: llm.ToolCallFn{Name: "index", Arguments: `{}`}}},
	}}}
	var steps []TraceStep
	answer, err := RunWithOptions(context.Background(), fc, "q", reg, func(s TraceStep) {
		steps = append(steps, s)
	}, RunOptions{})
	if err == nil {
		t.Fatal("expected terminal tool error to stop the run")
	}
	if answer != "" {
		t.Fatalf("answer = %q, want empty", answer)
	}
	if fc.i != 1 {
		t.Fatalf("upstream calls = %d, want 1 (no retry/self-correction)", fc.i)
	}
	errs := findSteps(steps, KindError)
	if len(errs) != 1 || errs[0].Detail != "index missing" {
		t.Fatalf("error trace = %+v, want one sanitized terminal status", errs)
	}
	if !errors.Is(err, terminalToolError{}) {
		t.Fatalf("original error must propagate, got %v", err)
	}
}
