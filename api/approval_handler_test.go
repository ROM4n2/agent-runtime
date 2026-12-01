package api

// 本文件覆盖 P13 的审批端点与 SSE 审批事件（ADR-0027 决策 6）。
// 重点是三条不可退化的契约：并发只允许一个 202、状态机错配一律 409、
// 批复后必须真正唤醒 worker 从断点续跑。

import (
	"agent-runtime/agent"
	"agent-runtime/llm"
	"agent-runtime/store"
	"agent-runtime/worker"
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// apiWriteActionTool 是待审批的假工具，记录真实执行次数。
type apiWriteActionTool struct {
	mu    sync.Mutex
	calls int
}

func (w *apiWriteActionTool) Spec() llm.Tool {
	return llm.Tool{Type: "function", Function: llm.FunctionSpec{Name: "write_action", Parameters: map[string]any{"type": "object"}}}
}

func (w *apiWriteActionTool) Execute(ctx context.Context, args json.RawMessage) (string, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.calls++
	return "written", nil
}

func (w *apiWriteActionTool) count() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.calls
}

// approvalFlowChatter 首次调用请求高危工具，其后返回终态文本。
type approvalFlowChatter struct {
	mu    sync.Mutex
	calls int
}

func (c *approvalFlowChatter) ChatWithTools(ctx context.Context, msgs []llm.Message, tools []llm.Tool) (*llm.AssistantTurn, error) {
	c.mu.Lock()
	c.calls++
	n := c.calls
	c.mu.Unlock()
	if n == 1 {
		return &llm.AssistantTurn{Content: "calling tool", ToolCalls: []llm.ToolCall{{
			ID: "call_write", Type: "function", Function: llm.ToolCallFn{Name: "write_action", Arguments: `{"row":7}`},
		}}}, nil
	}
	return &llm.AssistantTurn{Content: "final answer"}, nil
}

// taskOnlyStore 只实现 TaskStore：用于验证「存储不支持断点」时端点显式 501。
type taskOnlyStore struct{ store.TaskStore }

// postApprove 发一次审批请求。
func postApprove(mux *http.ServeMux, id, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest("POST", "/tasks/"+id+"/approve", strings.NewReader(body))
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	return rec
}

// getTask 轮询 GET /tasks/{id} 并解码对外契约。
func getTask(t *testing.T, mux *http.ServeMux, id string) map[string]any {
	t.Helper()
	req := httptest.NewRequest("GET", "/tasks/"+id, nil)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	var out map[string]any
	if err := json.NewDecoder(rec.Body).Decode(&out); err != nil {
		t.Fatalf("decode task: %v", err)
	}
	return out
}

// waitTaskStatus 轮询直到任务进入期望状态。
func waitTaskStatus(t *testing.T, mux *http.ServeMux, id, want string) map[string]any {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		task := getTask(t, mux, id)
		if task["status"] == want {
			return task
		}
		if time.Now().After(deadline) {
			t.Fatalf("task %s stayed %v, want %q", id, task["status"], want)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// submitTask 走完整提交路径（POST /run）并返回任务 ID。
func submitTask(t *testing.T, mux *http.ServeMux, prompt string) string {
	t.Helper()
	req := httptest.NewRequest("POST", "/run", strings.NewReader(`{"prompt":"`+prompt+`"}`))
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("run code = %d, want 202", rec.Code)
	}
	var created struct {
		TaskID string `json:"task_id"`
	}
	if err := json.NewDecoder(rec.Body).Decode(&created); err != nil {
		t.Fatalf("decode run response: %v", err)
	}
	return created.TaskID
}

// newApprovalE2E 装配真实 pool + store + 审批端点的完整链路。
func newApprovalE2E(t *testing.T, chatter agent.Chatter) (*http.ServeMux, *store.Store, *apiWriteActionTool) {
	t.Helper()
	s := store.NewStore()
	p := worker.NewPool(1, 30*time.Second, s, chatter)
	p.SetMaxQueueSize(100)
	p.SetCheckpointStore(s)
	p.SetApprovalTools([]string{"write_action"})
	tool := &apiWriteActionTool{}
	p.RegisterTool(tool)
	p.Start()
	t.Cleanup(func() { _ = p.Stop() })
	return NewHandler(s, p, "").Routes(), s, tool
}

// TestApprove_EndToEndSuspendThenResume 是 P13 的主干场景：
// POST /run → 挂起（pending_approval 可见）→ POST /approve → 从断点续跑到 done。
func TestApprove_EndToEndSuspendThenResume(t *testing.T) {
	mux, _, tool := newApprovalE2E(t, &approvalFlowChatter{})
	id := submitTask(t, mux, "写一条记录")

	suspended := waitTaskStatus(t, mux, id, store.StatusWaitingApproval)
	approval, ok := suspended["pending_approval"].(map[string]any)
	if !ok {
		t.Fatalf("pending_approval missing: %v", suspended)
	}
	if approval["call_id"] != "call_write" || approval["tool"] != "write_action" {
		t.Fatalf("pending_approval = %v, want call_write/write_action", approval)
	}
	if tool.count() != 0 {
		t.Fatalf("risky tool executed %d times before approval, want 0", tool.count())
	}

	rec := postApprove(mux, id, `{"call_id":"call_write","approved":true,"reason":"ok"}`)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("approve code = %d, want 202 (body=%s)", rec.Code, rec.Body.String())
	}
	var accepted map[string]string
	if err := json.NewDecoder(rec.Body).Decode(&accepted); err != nil {
		t.Fatalf("decode approve response: %v", err)
	}
	if accepted["status"] != store.StatusPending {
		t.Fatalf("approve response status = %q, want %q", accepted["status"], store.StatusPending)
	}

	done := waitTaskStatus(t, mux, id, store.StatusDone)
	if done["result"] != "final answer" {
		t.Fatalf("result = %v, want 'final answer'", done["result"])
	}
	if tool.count() != 1 {
		t.Fatalf("risky tool executed %d times, want exactly 1", tool.count())
	}
	if _, present := done["pending_approval"]; present {
		t.Fatalf("pending_approval still exposed on done task: %v", done)
	}
}

// TestApprove_ConcurrentRaceExactlyOneAccepted 对应 ADR-0027 验证项 2：
// 10 个并发批复恰好 1 个 202、9 个 409，否则人工审批可被重放成多次执行。
func TestApprove_ConcurrentRaceExactlyOneAccepted(t *testing.T) {
	s := store.NewStore()
	id := s.Create("race task")
	if err := s.Update(id, store.StatusRunning); err != nil {
		t.Fatalf("update running: %v", err)
	}
	if err := s.SuspendForApproval(context.Background(), store.CheckpointRecord{
		TaskID: id, Step: 0, PayloadJSON: "{}", PendingCallID: "call_1", PendingTool: "write_action",
	}); err != nil {
		t.Fatalf("suspend: %v", err)
	}
	runner := &fakeTaskRunner{traces: make(map[string][]agent.TraceStep)}
	mux := NewHandler(s, runner, "").Routes()

	const racers = 10
	codes := make([]int, racers)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < racers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			codes[i] = postApprove(mux, id, `{"call_id":"call_1","approved":true}`).Code
		}(i)
	}
	close(start)
	wg.Wait()

	accepted, conflicts := 0, 0
	for _, code := range codes {
		switch code {
		case http.StatusAccepted:
			accepted++
		case http.StatusConflict:
			conflicts++
		default:
			t.Fatalf("unexpected status code %d", code)
		}
	}
	if accepted != 1 || conflicts != racers-1 {
		t.Fatalf("accepted = %d, conflicts = %d; want 1 / %d", accepted, conflicts, racers-1)
	}
	// 只有胜出的那次能触发重新调度：多余 Enqueue 会让任务被重复领跑。
	if len(runner.enqueued) != 1 {
		t.Fatalf("enqueue called %d times, want 1", len(runner.enqueued))
	}
}

func TestApprove_RejectsMismatchedCallID(t *testing.T) {
	s := store.NewStore()
	id := s.Create("mismatch")
	if err := s.Update(id, store.StatusRunning); err != nil {
		t.Fatalf("update running: %v", err)
	}
	if err := s.SuspendForApproval(context.Background(), store.CheckpointRecord{
		TaskID: id, PendingCallID: "call_1", PendingTool: "write_action",
	}); err != nil {
		t.Fatalf("suspend: %v", err)
	}
	mux := NewHandler(s, &fakeTaskRunner{}, "").Routes()

	if rec := postApprove(mux, id, `{"call_id":"call_other","approved":true}`); rec.Code != http.StatusConflict {
		t.Fatalf("code = %d, want 409", rec.Code)
	}
	if task := getTask(t, mux, id); task["status"] != store.StatusWaitingApproval {
		t.Fatalf("status = %v, want waiting_approval（CAS 失败不得改动状态）", task["status"])
	}
}

func TestApprove_BadRequests(t *testing.T) {
	s := store.NewStore()
	id := s.Create("bad request")
	mux := NewHandler(s, &fakeTaskRunner{}, "").Routes()

	cases := []struct {
		name string
		id   string
		body string
		want int
	}{
		{"missing call_id", id, `{"approved":true}`, http.StatusBadRequest},
		{"invalid json", id, `{not json`, http.StatusBadRequest},
		{"unknown task", "missing-id", `{"call_id":"call_1","approved":true}`, http.StatusNotFound},
		{"not waiting", id, `{"call_id":"call_1","approved":true}`, http.StatusConflict},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if rec := postApprove(mux, tc.id, tc.body); rec.Code != tc.want {
				t.Fatalf("code = %d, want %d (body=%s)", rec.Code, tc.want, rec.Body.String())
			}
		})
	}
}

// TestApprove_UnsupportedStore 验证降级语义：存储不支持断点时显式 501，
// 不能假装受理——那会让客户端以为批复成功而任务永远停在挂起态。
func TestApprove_UnsupportedStore(t *testing.T) {
	s := store.NewStore()
	id := s.Create("no checkpoint support")
	mux := NewHandler(taskOnlyStore{TaskStore: s}, &fakeTaskRunner{}, "").Routes()

	if rec := postApprove(mux, id, `{"call_id":"call_1","approved":true}`); rec.Code != http.StatusNotImplemented {
		t.Fatalf("code = %d, want 501", rec.Code)
	}
}

// TestApprove_RejectAbortEndToEnd 覆盖「拒绝即中止」：终态为 failed/approval rejected，
// 且审批理由不进入对外 Task。
func TestApprove_RejectAbortEndToEnd(t *testing.T) {
	mux, _, tool := newApprovalE2E(t, &approvalFlowChatter{})
	id := submitTask(t, mux, "危险操作")
	waitTaskStatus(t, mux, id, store.StatusWaitingApproval)

	rec := postApprove(mux, id, `{"call_id":"call_write","approved":false,"reason":"policy violation","abort_on_reject":true}`)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("reject code = %d, want 202 (body=%s)", rec.Code, rec.Body.String())
	}
	failed := waitTaskStatus(t, mux, id, store.StatusFailed)
	if failed["error"] != "approval rejected" {
		t.Fatalf("error = %v, want 'approval rejected'", failed["error"])
	}
	if tool.count() != 0 {
		t.Fatalf("rejected tool executed %d times, want 0", tool.count())
	}
	if msg, _ := failed["error"].(string); strings.Contains(msg, "policy") {
		t.Fatalf("审批理由泄漏进对外 Task: %q", msg)
	}
}

// TestHandleEvents_EmitsApprovalRequired 覆盖 SSE 审批帧：
// 任务进入挂起态后，流必须以 event: approval_required 收尾而不是等 done。
func TestHandleEvents_EmitsApprovalRequired(t *testing.T) {
	s := store.NewStore()
	id := s.Create("sse approval")
	if err := s.Update(id, store.StatusRunning); err != nil {
		t.Fatalf("update running: %v", err)
	}
	tb := agent.NewTraceBuffer(16)
	runner := &fakeTaskRunner{
		traces:  make(map[string][]agent.TraceStep),
		buffers: map[string]*agent.TraceBuffer{id: tb},
	}
	srv := httptest.NewServer(NewHandler(s, runner, "").Routes())
	defer srv.Close()

	resp, err := http.Get(srv.URL + "/tasks/" + id + "/events")
	if err != nil {
		t.Fatalf("GET events: %v", err)
	}
	defer resp.Body.Close()

	// 挂起是异步发生的：SSE 必须靠状态机感知，而不是靠 trace 事件本身。
	tb.Append(agent.TraceStep{Step: 0, Kind: agent.KindApprovalRequired, Tool: "write_action", CallID: "call_1"})
	if err := s.SuspendForApproval(context.Background(), store.CheckpointRecord{
		TaskID: id, Step: 0, PayloadJSON: "{}", PendingCallID: "call_1", PendingTool: "write_action",
		PendingArgs: `{"row":7}`,
	}); err != nil {
		t.Fatalf("suspend: %v", err)
	}

	var (
		body     strings.Builder
		sawFrame bool
		deadline = time.Now().Add(3 * time.Second)
	)
	scanner := bufio.NewScanner(resp.Body)
	for scanner.Scan() {
		line := scanner.Text()
		body.WriteString(line + "\n")
		if line == "event: approval_required" {
			sawFrame = true
		}
		if time.Now().After(deadline) {
			break
		}
	}
	if !sawFrame {
		t.Fatalf("missing approval_required frame, body=%q", body.String())
	}
	if !strings.Contains(body.String(), `"call_id":"call_1"`) {
		t.Fatalf("approval frame lost pending_approval payload: %q", body.String())
	}
	if strings.Contains(body.String(), "event: done") {
		t.Fatalf("suspended task must not emit done, body=%q", body.String())
	}
}
