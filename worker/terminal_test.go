package worker

import (
	"agent-runtime/agent"
	"context"
	"errors"
	"fmt"
	"testing"
)

// terminalStatusErr 模拟工具暴露脱敏终态文案（如 index missing）。
type terminalStatusErr struct{ status string }

func (e *terminalStatusErr) Error() string          { return "tool failed: " + e.status }
func (e *terminalStatusErr) TerminalStatus() string { return e.status }

func TestClassifyTerminal(t *testing.T) {
	cancelCtx, cancel := context.WithCancelCause(context.Background())
	cancel(&userCancelCause{reason: "user clicked stop"})

	deadlineCtx, deadlineCancel := context.WithTimeout(context.Background(), 0)
	defer deadlineCancel()
	<-deadlineCtx.Done()

	shutdownCtx, shutdownCancel := context.WithCancel(context.Background())
	shutdownCancel()

	cases := []struct {
		name       string
		ctx        context.Context
		err        error
		wantStatus string
		wantGov    string
	}{
		{"user cancel", cancelCtx, context.Canceled, "canceled: user clicked stop", ""},
		{"task timeout", deadlineCtx, context.DeadlineExceeded, "task timeout", ""},
		{"server shutdown", shutdownCtx, context.Canceled, "server shutdown", ""},
		{"budget exceeded", context.Background(), fmt.Errorf("%w: tokens 120/100", agent.ErrBudgetExceeded), "budget exceeded", "budget_exceeded"},
		{"tool denied", context.Background(), fmt.Errorf("%w: shell", agent.ErrToolNotAllowed), "tool not allowed", "tool_not_allowed"},
		{"max steps", context.Background(), errors.New("agent exceeded max steps"), "max steps exceeded", ""},
		{"terminal classifier", context.Background(), &terminalStatusErr{status: "index missing"}, "index missing", ""},
		{"upstream", context.Background(), errors.New("llm: status 500: secret body"), "upstream error", ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dec := classifyTerminal(c.ctx, c.err)
			if dec.Err.Error() != c.wantStatus {
				t.Fatalf("status = %q, want %q", dec.Err.Error(), c.wantStatus)
			}
			if dec.Governance != c.wantGov {
				t.Fatalf("governance = %q, want %q", dec.Governance, c.wantGov)
			}
		})
	}
}

// TestClassifyTerminal_DoesNotLeakUpstreamBody 断言终态文案绝不含上游响应体。
func TestClassifyTerminal_DoesNotLeakUpstreamBody(t *testing.T) {
	secret := "sk-live-123456"
	dec := classifyTerminal(context.Background(), errors.New("llm: status 401: "+secret))
	if dec.Err.Error() == secret || dec.Err.Error() != "upstream error" {
		t.Fatalf("terminal status leaked upstream body: %q", dec.Err.Error())
	}
}
