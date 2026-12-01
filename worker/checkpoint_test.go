package worker

// 本文件覆盖 P13 在调度层的行为（ADR-0027 决策 1/3/4/6）：
// 挂起必须真正让出 worker 槽位、批复后从断点续跑、终态必须清理断点。

import (
	"agent-runtime/agent"
	"agent-runtime/llm"
	"agent-runtime/metrics"
	"agent-runtime/store"
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"
)

// writeActionTool 是被强制审批的假工具，记录执行次数。
type writeActionTool struct {
	mu    sync.Mutex
	calls int
}

func (w *writeActionTool) Spec() llm.Tool {
	return llm.Tool{Type: "function", Function: llm.FunctionSpec{Name: "write_action", Parameters: map[string]any{"type": "object"}}}
}

func (w *writeActionTool) Execute(ctx context.Context, args json.RawMessage) (string, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.calls++
	return "written", nil
}

func (w *writeActionTool) count() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.calls
}

// approvalChatter 首次调用要求执行高危工具，其后返回终态文本。
type approvalChatter struct {
	mu    sync.Mutex
	calls int
}

func (c *approvalChatter) ChatWithTools(ctx context.Context, msgs []llm.Message, tools []llm.Tool) (*llm.AssistantTurn, error) {
	c.mu.Lock()
	c.calls++
	n := c.calls
	c.mu.Unlock()
	if n == 1 {
		return &llm.AssistantTurn{Content: "calling tool", ToolCalls: []llm.ToolCall{{
			ID: "call_write", Type: "function", Function: llm.ToolCallFn{Name: "write_action", Arguments: `{"row":1}`},
		}}}, nil
	}
	return &llm.AssistantTurn{Content: "final result"}, nil
}

// resumeTimeout 是等待挂起/批复/续跑完成的统一上限。
const resumeTimeout = 5 * time.Second

// newApprovalPool 装配「内存 store + 断点存储 + 强制审批名单」的池。
func newApprovalPool(t *testing.T, size int, chatter agent.Chatter) (*Pool, *store.Store) {
	t.Helper()
	s := store.NewStore()
	// 复刻 main.go 的装配：挂起数 gauge 在 scrape 时实时读存储，因此必须把
	// 数据源接到本池自己的 store 上；cli 不装配时该指标压根不输出。
	metrics.SetWaitingApprovalSource(s.WaitingApprovalCount)
	t.Cleanup(func() { metrics.SetWaitingApprovalSource(nil) })
	p := NewPool(size, 30*time.Second, s, chatter)
	p.SetMaxQueueSize(100)
	p.SetCheckpointStore(s)
	p.SetApprovalTools([]string{"write_action"})
	p.RegisterTool(&writeActionTool{})
	p.Start()
	t.Cleanup(func() { _ = p.Stop() })
	return p, s
}

// TestPool_ApprovalSuspendReleasesWorkerSlot 是 ADR-0027 决策 1 的承重墙：
// worker_concurrency=1 时任务 A 挂起审批期间，任务 B 必须能正常跑完。
// 若把等待人工批复实现成阻塞 Execute，B 会被 A 永久占死的槽位挡住。
func TestPool_ApprovalSuspendReleasesWorkerSlot(t *testing.T) {
	p, s := newApprovalPool(t, 1, &approvalChatter{})
	// 基线必须在新池（新 store）装配之后读：指标是进程级全局状态，
	// 上一个测试留下的挂起任务不在这里，计数天然从 0 起算。
	baseRunning := gaugeValue(t, "agent_tasks_running")
	baseSuspended := gaugeValue(t, "agent_tasks_waiting_approval")
	ctx := context.Background()

	idA := s.Create("task a")
	if err := p.Enqueue(idA); err != nil {
		t.Fatalf("enqueue A: %v", err)
	}
	suspended := waitForStatus(t, s, idA, store.StatusWaitingApproval, resumeTimeout)
	if suspended.PendingApproval == nil {
		t.Fatal("waiting_approval task must expose pending_approval")
	}
	if suspended.PendingApproval.CallID != "call_write" || suspended.PendingApproval.Tool != "write_action" {
		t.Fatalf("pending_approval = %+v, want call_write/write_action", *suspended.PendingApproval)
	}
	// 槽位必须已释放：挂起不占 worker，也不该残留在飞计数里。
	if got := gaugeValue(t, "agent_tasks_running") - baseRunning; got != 0 {
		t.Fatalf("running delta = %d while suspended, want 0 (slot must be released)", got)
	}
	if got := gaugeValue(t, "agent_tasks_waiting_approval") - baseSuspended; got != 1 {
		t.Fatalf("waiting_approval gauge delta = %d, want 1", got)
	}

	idB := s.Create("task b")
	if err := p.Enqueue(idB); err != nil {
		t.Fatalf("enqueue B: %v", err)
	}
	waitForStatus(t, s, idB, store.StatusDone, resumeTimeout)
	if got, _ := s.Get(idA); got.Status != store.StatusWaitingApproval {
		t.Fatalf("task A status = %q after B finished, want %q", got.Status, store.StatusWaitingApproval)
	}

	// 人工批准后重新入队，A 从断点续跑直至完成。
	if err := s.ResolveApproval(ctx, idA, "call_write", `{"call_id":"call_write","approved":true}`); err != nil {
		t.Fatalf("resolve approval: %v", err)
	}
	if err := p.Enqueue(idA); err != nil {
		t.Fatalf("enqueue A after approval: %v", err)
	}
	done := waitForStatus(t, s, idA, store.StatusDone, resumeTimeout)
	if done.Result != "final result" {
		t.Fatalf("task A result = %q, want 'final result'", done.Result)
	}
	if _, ok, err := s.LoadCheckpoint(ctx, idA); err != nil || ok {
		t.Fatalf("checkpoint after done = (present=%v, err=%v), want deleted", ok, err)
	}
}

// TestPool_ResumeFromCheckpointSkipsCompletedStep 对应 ADR-0027 验证项 4：
// 崩溃恢复从 step=1 断点续跑，而不是从 step=0 重跑、重复烧钱与重复副作用。
func TestPool_ResumeFromCheckpointSkipsCompletedStep(t *testing.T) {
	s := store.NewStore()
	ctx := context.Background()
	id := s.Create("resume me")
	if err := s.Update(id, store.StatusRunning); err != nil {
		t.Fatalf("update running: %v", err)
	}
	// 模拟「上个进程在第 1 步之后崩溃」：断点里已含 calc 的工具结果。
	cp := agent.Checkpoint{
		Step: 1,
		Turns: []llm.Message{
			{Role: "user", Content: "resume me"},
			{Role: "assistant", Content: "calling tools", ToolCalls: []llm.ToolCall{
				{ID: "call_calc", Type: "function", Function: llm.ToolCallFn{Name: "calculate"}},
			}},
			{Role: "tool", Content: "42", ToolCallID: "call_calc"},
		},
		ToolCalls: 1,
	}
	payload, err := json.Marshal(cp)
	if err != nil {
		t.Fatalf("marshal checkpoint: %v", err)
	}
	if err := s.SaveCheckpoint(ctx, store.CheckpointRecord{TaskID: id, Step: 1, PayloadJSON: string(payload)}); err != nil {
		t.Fatalf("save checkpoint: %v", err)
	}

	pending, failed, err := s.RecoverTasks(ctx)
	if err != nil {
		t.Fatalf("RecoverTasks: %v", err)
	}
	if failed != 0 || len(pending) != 1 || pending[0] != id {
		t.Fatalf("recover = pending %v / failed %d, want [%s] / 0", pending, failed, id)
	}

	chatter := &recordingChatter{replyContent: "resumed final"}
	p := NewPool(1, 30*time.Second, s, chatter)
	p.SetMaxQueueSize(100)
	p.SetCheckpointStore(s)
	p.Start()
	defer p.Stop()

	if err := p.Enqueue(id); err != nil {
		t.Fatalf("enqueue: %v", err)
	}
	done := waitForStatus(t, s, id, store.StatusDone, resumeTimeout)
	if done.Result != "resumed final" {
		t.Fatalf("result = %q, want 'resumed final'", done.Result)
	}

	// 上游第一次收到的消息流必须已含上个进程算出的工具结果——这就是「没重跑」的证据。
	calls := chatter.getCalls()
	if len(calls) == 0 {
		t.Fatal("upstream chatter was never called after resume")
	}
	var sawTool bool
	for _, m := range calls[0] {
		if m.Role == "tool" && m.ToolCallID == "call_calc" {
			sawTool = true
		}
	}
	if !sawTool {
		t.Fatalf("resumed messages lost the completed tool result: %+v", calls[0])
	}
	if _, ok, _ := s.LoadCheckpoint(ctx, id); ok {
		t.Fatal("checkpoint must be cleaned up on terminal state")
	}
}

// TestPool_ApprovalRejectAbortIsCoarseTerminal 验证 ADR-0027 决策 4 的中止分支：
// AbortOnReject 直接落粗粒度终态，理由不进会被序列化返回的 Task。
func TestPool_ApprovalRejectAbortIsCoarseTerminal(t *testing.T) {
	p, s := newApprovalPool(t, 1, &approvalChatter{})
	ctx := context.Background()

	id := s.Create("reject me")
	if err := p.Enqueue(id); err != nil {
		t.Fatalf("enqueue: %v", err)
	}
	waitForStatus(t, s, id, store.StatusWaitingApproval, resumeTimeout)

	decision := `{"call_id":"call_write","approved":false,"reason":"internal ticket #42","abort_on_reject":true}`
	if err := s.ResolveApproval(ctx, id, "call_write", decision); err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if err := p.Enqueue(id); err != nil {
		t.Fatalf("re-enqueue: %v", err)
	}

	failed := waitForStatus(t, s, id, store.StatusFailed, resumeTimeout)
	if failed.Error != "approval rejected" {
		t.Fatalf("task error = %q, want 'approval rejected'", failed.Error)
	}
}

// TestPool_ApprovalWithoutCheckpointStoreFailsClosed 锁死降级语义：
// 没有断点存储就没法挂起（没人能唤醒），必须显式失败而不是留下 running 幽灵。
func TestPool_ApprovalWithoutCheckpointStoreFailsClosed(t *testing.T) {
	s := store.NewStore()
	p := NewPool(1, 30*time.Second, s, &approvalChatter{})
	p.SetMaxQueueSize(100)
	p.SetApprovalTools([]string{"write_action"}) // 有审批要求，但故意不装配断点存储
	p.RegisterTool(&writeActionTool{})
	p.Start()
	defer p.Stop()

	id := s.Create("no checkpoint store")
	if err := p.Enqueue(id); err != nil {
		t.Fatalf("enqueue: %v", err)
	}
	failed := waitForStatus(t, s, id, store.StatusFailed, resumeTimeout)
	if failed.Error != "internal error" {
		t.Fatalf("task error = %q, want 'internal error'", failed.Error)
	}
}
