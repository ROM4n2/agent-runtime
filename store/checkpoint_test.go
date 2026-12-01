package store

// 本文件覆盖 P13 步骤级断点与人工审批状态机（ADR-0027 决策 1/5/6）：
// 内存与 SQLite 两种后端必须给出同一套语义——挂起只从非终态进入、
// 审批决议按 call_id 做 CAS、终态仍只能由 Complete 写。

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"
)

// suspendFixture 造一个「已被 worker 抢占」的任务并落一份断点，
// 返回任务 ID 与断点记录。两种后端共用同一构造，避免测试各自漂移。
func suspendFixture(t *testing.T, ts TaskStore, cps CheckpointStore, args string) (string, CheckpointRecord) {
	t.Helper()
	id := ts.Create("approval prompt")
	if err := ts.Update(id, StatusRunning); err != nil {
		t.Fatalf("update running: %v", err)
	}
	rec := CheckpointRecord{
		TaskID:        id,
		Step:          1,
		PayloadJSON:   `{"step":1,"pending_calls":[{"id":"call_2"}]}`,
		PendingCallID: "call_2",
		PendingTool:   "write_action",
		PendingArgs:   args,
	}
	if err := cps.SuspendForApproval(context.Background(), rec); err != nil {
		t.Fatalf("SuspendForApproval: %v", err)
	}
	return id, rec
}

// assertSuspended 断言任务处于 waiting_approval 且对外预览已按 512 字节截断。
func assertSuspended(t *testing.T, ts TaskStore, id, toolName string) {
	t.Helper()
	task, err := ts.Get(id)
	if err != nil {
		t.Fatalf("get suspended task: %v", err)
	}
	if task.Status != StatusWaitingApproval {
		t.Fatalf("status = %q, want %q", task.Status, StatusWaitingApproval)
	}
	if task.PendingApproval == nil {
		t.Fatal("PendingApproval is nil on waiting_approval task")
	}
	if task.PendingApproval.CallID != "call_2" || task.PendingApproval.Tool != toolName {
		t.Fatalf("pending_approval = %+v, want call_2/%s", *task.PendingApproval, toolName)
	}
	if n := len(task.PendingApproval.ArgumentsPreview); n > MaxApprovalPreviewBytes {
		t.Fatalf("arguments preview = %d bytes, want <= %d", n, MaxApprovalPreviewBytes)
	}
}

// assertResolvedPending 断言审批决议已落库并把任务切回 pending，且对外不再暴露预览。
func assertResolvedPending(t *testing.T, ts TaskStore, cps CheckpointStore, id, decisionJSON string) {
	t.Helper()
	task, err := ts.Get(id)
	if err != nil {
		t.Fatalf("get resolved task: %v", err)
	}
	if task.Status != StatusPending {
		t.Fatalf("status after resolve = %q, want %q", task.Status, StatusPending)
	}
	if task.PendingApproval != nil {
		t.Fatalf("PendingApproval = %+v, want nil after resolve", *task.PendingApproval)
	}
	rec, ok, err := cps.LoadCheckpoint(context.Background(), id)
	if err != nil {
		t.Fatalf("LoadCheckpoint: %v", err)
	}
	if !ok {
		t.Fatal("checkpoint disappeared after resolve")
	}
	if rec.DecisionJSON != decisionJSON {
		t.Fatalf("decision_json = %q, want %q", rec.DecisionJSON, decisionJSON)
	}
	// 决议已消费：pending_call_id 必须清空，崩溃后才会按可续跑断点重灌。
	if rec.PendingCallID != "" {
		t.Fatalf("pending_call_id = %q, want empty after resolve", rec.PendingCallID)
	}
}

func TestStore_SuspendForApproval(t *testing.T) {
	s := NewStore()
	id, _ := suspendFixture(t, s, s, strings.Repeat("x", MaxApprovalPreviewBytes*2))
	assertSuspended(t, s, id, "write_action")
}

func TestStore_SuspendForApproval_RejectsTerminalTask(t *testing.T) {
	s := NewStore()
	id := s.Create("done task")
	if err := s.Complete(id, "ok", nil); err != nil {
		t.Fatalf("complete: %v", err)
	}
	err := s.SuspendForApproval(context.Background(), CheckpointRecord{TaskID: id, PendingCallID: "call_1"})
	if !errors.Is(err, ErrConflict) {
		t.Fatalf("SuspendForApproval on done task = %v, want ErrConflict", err)
	}
}

func TestStore_SuspendForApproval_UnknownTask(t *testing.T) {
	s := NewStore()
	err := s.SuspendForApproval(context.Background(), CheckpointRecord{TaskID: "missing"})
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("SuspendForApproval on missing task = %v, want ErrNotFound", err)
	}
}

func TestStore_ResolveApproval(t *testing.T) {
	s := NewStore()
	id, _ := suspendFixture(t, s, s, "{}")
	decision := `{"call_id":"call_2","approved":true}`

	if err := s.ResolveApproval(context.Background(), id, "call_other", decision); !errors.Is(err, ErrConflict) {
		t.Fatalf("resolve with wrong call_id = %v, want ErrConflict", err)
	}
	assertSuspended(t, s, id, "write_action") // CAS 失败不得改动状态

	if err := s.ResolveApproval(context.Background(), id, "call_2", decision); err != nil {
		t.Fatalf("resolve: %v", err)
	}
	assertResolvedPending(t, s, s, id, decision)

	if err := s.ResolveApproval(context.Background(), id, "call_2", decision); !errors.Is(err, ErrConflict) {
		t.Fatalf("second resolve = %v, want ErrConflict", err)
	}
}

func TestStore_ResolveApproval_UnknownTask(t *testing.T) {
	s := NewStore()
	if err := s.ResolveApproval(context.Background(), "missing", "call_1", "{}"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("resolve missing task = %v, want ErrNotFound", err)
	}
}

// TestStore_ResolveApproval_ConcurrentCAS 是 ADR-0027 决策 6 的承重墙：
// 10 个并发审批提交必须恰好 1 个成功、9 个 409，否则人工审批可被重放。
func TestStore_ResolveApproval_ConcurrentCAS(t *testing.T) {
	s := NewStore()
	id, _ := suspendFixture(t, s, s, "{}")

	assertExactlyOneWinner(t, 10, func() error {
		return s.ResolveApproval(context.Background(), id, "call_2", `{"approved":true}`)
	})
}

// assertExactlyOneWinner 并发执行 n 次 fn，断言成功恰好 1 次、其余均为 ErrConflict。
func assertExactlyOneWinner(t *testing.T, n int, fn func() error) {
	t.Helper()
	errs := make([]error, n)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start // 同一时刻起跑，最大化竞争窗口
			errs[i] = fn()
		}(i)
	}
	close(start)
	wg.Wait()

	okCount, conflictCount := 0, 0
	for _, err := range errs {
		switch {
		case err == nil:
			okCount++
		case errors.Is(err, ErrConflict):
			conflictCount++
		default:
			t.Fatalf("unexpected error from racing resolve: %v", err)
		}
	}
	if okCount != 1 || conflictCount != n-1 {
		t.Fatalf("ok = %d, conflict = %d; want 1 / %d", okCount, conflictCount, n-1)
	}
}

func TestStore_CheckpointLifecycle(t *testing.T) {
	s := NewStore()
	ctx := context.Background()
	rec := CheckpointRecord{TaskID: "t1", Step: 2, PayloadJSON: "payload", PendingCallID: "call_1"}

	if _, ok, err := s.LoadCheckpoint(ctx, "t1"); err != nil || ok {
		t.Fatalf("load missing checkpoint = (%v, %v), want (false, nil)", ok, err)
	}
	if err := s.SaveCheckpoint(ctx, rec); err != nil {
		t.Fatalf("SaveCheckpoint: %v", err)
	}
	got, ok, err := s.LoadCheckpoint(ctx, "t1")
	if err != nil || !ok {
		t.Fatalf("LoadCheckpoint = (%v, %v), want (true, nil)", ok, err)
	}
	if got.Step != 2 || got.PayloadJSON != "payload" || got.PendingCallID != "call_1" {
		t.Fatalf("checkpoint = %+v, want step 2 / payload / call_1", got)
	}
	if got.UpdatedAt.IsZero() {
		t.Fatal("UpdatedAt not defaulted")
	}
	if err := s.DeleteCheckpoint(ctx, "t1"); err != nil {
		t.Fatalf("DeleteCheckpoint: %v", err)
	}
	if _, ok, _ := s.LoadCheckpoint(ctx, "t1"); ok {
		t.Fatal("checkpoint still present after delete")
	}
	// 幂等：终态清理路径可能重复调用，缺失不应报错。
	if err := s.DeleteCheckpoint(ctx, "t1"); err != nil {
		t.Fatalf("DeleteCheckpoint missing = %v, want nil", err)
	}
}

// TestStore_RecoverTasks_ResumesFromCheckpoint 锁死「有断点的僵尸 running 回 pending，
// 无断点的维持原 failed 语义」——前者是 P13 防重跑的核心，后者是不可退化的旧契约。
func TestStore_RecoverTasks_ResumesFromCheckpoint(t *testing.T) {
	s := NewStore()
	suspended, _ := suspendFixture(t, s, s, "{}")
	resumable := s.Create("with checkpoint")
	if err := s.Update(resumable, StatusRunning); err != nil {
		t.Fatalf("update running: %v", err)
	}
	if err := s.SaveCheckpoint(context.Background(), CheckpointRecord{TaskID: resumable, Step: 3, PayloadJSON: "{}"}); err != nil {
		t.Fatalf("SaveCheckpoint: %v", err)
	}
	zombie := s.Create("no checkpoint")
	if err := s.Update(zombie, StatusRunning); err != nil {
		t.Fatalf("update running: %v", err)
	}

	pending, failed, err := s.RecoverTasks(context.Background())
	if err != nil {
		t.Fatalf("RecoverTasks: %v", err)
	}
	if failed != 1 {
		t.Fatalf("failed = %d, want 1 (only the zombie without checkpoint)", failed)
	}
	var found bool
	for _, id := range pending {
		if id == suspended {
			t.Fatalf("task suspended for approval must not be requeued, pending = %v", pending)
		}
		if id == resumable {
			found = true
		}
	}
	if !found {
		t.Fatalf("pending = %v, want it to contain resumable task %s", pending, resumable)
	}
	if got, _ := s.Get(resumable); got.Status != StatusPending {
		t.Fatalf("status = %q, want %q", got.Status, StatusPending)
	}
	if got, _ := s.Get(zombie); got.Status != StatusFailed || got.Error != ErrMsgServerRestart {
		t.Fatalf("zombie = %+v, want failed with %q", got, ErrMsgServerRestart)
	}
	if got, _ := s.Get(suspended); got.Status != StatusWaitingApproval {
		t.Fatalf("suspended status = %q, want %q", got.Status, StatusWaitingApproval)
	}
}

// TestSQLStore_CheckpointPersistsAcrossReopen 证明断点真正落盘：
// 进程重启后审批上下文仍在，人工批复能命中同一个 call_id。
func TestSQLStore_CheckpointPersistsAcrossReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "checkpoint.db")
	s, err := NewSQLStore(path)
	if err != nil {
		t.Fatalf("NewSQLStore: %v", err)
	}
	id, rec := suspendFixture(t, s, s, strings.Repeat("y", MaxApprovalPreviewBytes*2))
	assertSuspended(t, s, id, "write_action")
	if err := s.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	s, err = NewSQLStore(path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer s.Close()
	assertSuspended(t, s, id, "write_action")

	got, ok, err := s.LoadCheckpoint(context.Background(), id)
	if err != nil || !ok {
		t.Fatalf("LoadCheckpoint after reopen = (%v, %v), want (true, nil)", ok, err)
	}
	if got.PayloadJSON != rec.PayloadJSON || got.Step != rec.Step {
		t.Fatalf("checkpoint after reopen = %+v, want payload/step preserved", got)
	}
}

func TestSQLStore_ResolveApproval(t *testing.T) {
	s := newSQLStore(t)
	id, _ := suspendFixture(t, s, s, "{}")
	decision := `{"call_id":"call_2","approved":false}`

	if err := s.ResolveApproval(context.Background(), "missing", "call_2", decision); !errors.Is(err, ErrNotFound) {
		t.Fatalf("resolve missing = %v, want ErrNotFound", err)
	}
	if err := s.ResolveApproval(context.Background(), id, "call_other", decision); !errors.Is(err, ErrConflict) {
		t.Fatalf("resolve wrong call_id = %v, want ErrConflict", err)
	}
	if err := s.ResolveApproval(context.Background(), id, "call_2", decision); err != nil {
		t.Fatalf("resolve: %v", err)
	}
	assertResolvedPending(t, s, s, id, decision)
	if err := s.ResolveApproval(context.Background(), id, "call_2", decision); !errors.Is(err, ErrConflict) {
		t.Fatalf("second resolve = %v, want ErrConflict", err)
	}
}

func TestSQLStore_ResolveApproval_ConcurrentCAS(t *testing.T) {
	s := newSQLStore(t)
	id, _ := suspendFixture(t, s, s, "{}")
	assertExactlyOneWinner(t, 10, func() error {
		return s.ResolveApproval(context.Background(), id, "call_2", `{"approved":true}`)
	})
}

func TestSQLStore_RecoverTasks_ResumesFromCheckpoint(t *testing.T) {
	path := filepath.Join(t.TempDir(), "recover-checkpoint.db")
	s, err := NewSQLStore(path)
	if err != nil {
		t.Fatalf("NewSQLStore: %v", err)
	}
	resumable := s.Create("resumable")
	if err := s.Update(resumable, StatusRunning); err != nil {
		t.Fatalf("update running: %v", err)
	}
	if err := s.SaveCheckpoint(context.Background(), CheckpointRecord{
		TaskID: resumable, Step: 2, PayloadJSON: `{"step":2}`, UpdatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("SaveCheckpoint: %v", err)
	}
	zombie := s.Create("zombie")
	if err := s.Update(zombie, StatusRunning); err != nil {
		t.Fatalf("update running: %v", err)
	}
	suspended, _ := suspendFixture(t, s, s, "{}")

	// 模拟进程被 Kill 后重启：状态机修复必须在真实重开路径上成立。
	if err := s.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	s, err = NewSQLStore(path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer s.Close()

	pending, failed, err := s.RecoverTasks(context.Background())
	if err != nil {
		t.Fatalf("RecoverTasks: %v", err)
	}
	if failed != 1 {
		t.Fatalf("failed = %d, want 1", failed)
	}
	var found bool
	for _, id := range pending {
		if id == resumable {
			found = true
		}
	}
	if !found {
		t.Fatalf("pending = %v, want it to contain %s", pending, resumable)
	}
	if got, _ := s.Get(resumable); got.Status != StatusPending {
		t.Fatalf("resumable status = %q, want %q", got.Status, StatusPending)
	}
	if got, _ := s.Get(zombie); got.Status != StatusFailed || got.Error != ErrMsgServerRestart {
		t.Fatalf("zombie = %+v, want failed with %q", got, ErrMsgServerRestart)
	}
	if got, _ := s.Get(suspended); got.Status != StatusWaitingApproval {
		t.Fatalf("suspended status = %q, want %q", got.Status, StatusWaitingApproval)
	}
}

// TestArgsPreview 锁死对外预览的截断契约：不超限原样返回，超限按 512 字节截断。
func TestArgsPreview(t *testing.T) {
	if got := ArgsPreview("short"); got != "short" {
		t.Fatalf("ArgsPreview(short) = %q", got)
	}
	long := strings.Repeat("a", MaxApprovalPreviewBytes+100)
	if got := ArgsPreview(long); len(got) != MaxApprovalPreviewBytes {
		t.Fatalf("len = %d, want %d", len(got), MaxApprovalPreviewBytes)
	}
	// 多字节字符不能被切成半个 rune（否则对外 JSON 会出现非法 UTF-8）。
	wide := strings.Repeat("审", MaxApprovalPreviewBytes)
	got := ArgsPreview(wide)
	if len(got) > MaxApprovalPreviewBytes {
		t.Fatalf("len = %d, want <= %d", len(got), MaxApprovalPreviewBytes)
	}
	if !utf8.ValidString(got) {
		t.Fatal("ArgsPreview produced invalid UTF-8")
	}
}
