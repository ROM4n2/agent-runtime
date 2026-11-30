package worker

import (
	"context"
	"encoding/json"
	"sync/atomic"
	"testing"
	"time"

	"agent-runtime/llm"
	"agent-runtime/store"
)

// panicTool 故意 panic，验证 worker 的 recover 不会让进程级崩溃。
type panicTool struct{}

func (panicTool) Spec() llm.Tool {
	return llm.Tool{Type: "function", Function: llm.FunctionSpec{Name: "boom", Parameters: map[string]any{"type": "object"}}}
}

func (panicTool) Execute(context.Context, json.RawMessage) (string, error) { panic("tool exploded") }

// panicThenOKChatter 第一次返回工具调用触发 panic，之后返回正常答案，
// 从而同时验证「任务失败」与「worker 仍能继续消费」。
type panicThenOKChatter struct{ calls atomic.Int32 }

func (c *panicThenOKChatter) ChatWithTools(context.Context, []llm.Message, []llm.Tool) (*llm.AssistantTurn, error) {
	if c.calls.Add(1) == 1 {
		return &llm.AssistantTurn{
			Content: "",
			ToolCalls: []llm.ToolCall{{
				ID: "c1", Type: "function",
				Function: llm.ToolCallFn{Name: "boom", Arguments: `{}`},
			}},
		}, nil
	}
	return &llm.AssistantTurn{Content: "recovered"}, nil
}

func TestPool_RecoversFromToolPanic(t *testing.T) {
	s := store.NewStore()
	p := NewPool(1, 5*time.Second, s, &panicThenOKChatter{})
	p.RegisterTool(panicTool{})
	p.Start()
	defer p.Stop()

	id1 := s.Create("panic")
	if err := p.Enqueue(id1); err != nil {
		t.Fatalf("enqueue panic task: %v", err)
	}
	waitTaskStatus(t, s, id1, store.StatusFailed)

	id2 := s.Create("ok")
	if err := p.Enqueue(id2); err != nil {
		t.Fatalf("enqueue after panic: %v", err)
	}
	waitTaskStatus(t, s, id2, store.StatusDone)
}

func waitTaskStatus(t *testing.T, s *store.Store, id, want string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		task, err := s.Get(id)
		if err != nil {
			t.Fatalf("get task %s: %v", id, err)
		}
		if task.Status == want {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	task, _ := s.Get(id)
	t.Fatalf("task %s status = %q, want %q", id, task.Status, want)
}
