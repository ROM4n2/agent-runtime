package store

// 本文件锁死挂起审批计数（store.ApprovalCounter）的口径：它是 /metrics 上
// agent_tasks_waiting_approval 的唯一数据源（ADR-0027）。两种后端必须给出
// 同一个答案，否则同一份配置换个 db_path 就会报出两套积压。

import (
	"context"
	"testing"
)

// suspendForTest 把任务从 running 挂起为 waiting_approval，模拟 worker 的挂起路径。
func suspendForTest(t *testing.T, ctx context.Context, ts TaskStore, cps CheckpointStore, id, tool string) {
	t.Helper()
	if err := ts.Update(id, StatusRunning); err != nil {
		t.Fatalf("update running: %v", err)
	}
	if err := cps.SuspendForApproval(ctx, CheckpointRecord{
		TaskID: id, PendingCallID: "call_1", PendingTool: tool, PendingArgs: `{"row":1}`,
	}); err != nil {
		t.Fatalf("suspend: %v", err)
	}
}

// TestStore_WaitingApprovalCount 覆盖内存后端：挂起 +1、批复归 0，且排队任务不串味。
func TestStore_WaitingApprovalCount(t *testing.T) {
	s := NewStore()
	ctx := context.Background()

	if n, err := s.WaitingApprovalCount(ctx); err != nil || n != 0 {
		t.Fatalf("空 store = (%d, %v), want (0, nil)", n, err)
	}

	id := s.Create("needs approval")
	// 排队中的任务属于 pending，不是挂起审批：两个口径不能互相污染。
	queued := s.Create("still queued")
	suspendForTest(t, ctx, s, s, id, "write_action")

	if n, err := s.WaitingApprovalCount(ctx); err != nil || n != 1 {
		t.Fatalf("挂起后 = (%d, %v), want (1, nil)", n, err)
	}
	if pending, err := s.PendingCount(ctx); err != nil || pending != 1 {
		t.Fatalf("pending = (%d, %v), want (1, nil)（只有 queued 在排队）", pending, err)
	}

	if err := s.ResolveApproval(ctx, id, "call_1", `{"call_id":"call_1","approved":true}`); err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if n, err := s.WaitingApprovalCount(ctx); err != nil || n != 0 {
		t.Fatalf("批复后 = (%d, %v), want (0, nil)", n, err)
	}
	_ = queued
}

// TestSQLStore_WaitingApprovalCount 覆盖 SQLite 后端：同一口径，走 status 索引聚合。
func TestSQLStore_WaitingApprovalCount(t *testing.T) {
	s := newSQLStore(t)
	ctx := context.Background()

	if n, err := s.WaitingApprovalCount(ctx); err != nil || n != 0 {
		t.Fatalf("空 store = (%d, %v), want (0, nil)", n, err)
	}

	id := s.Create("needs approval")
	suspendForTest(t, ctx, s, s, id, "write_action")

	if n, err := s.WaitingApprovalCount(ctx); err != nil || n != 1 {
		t.Fatalf("挂起后 = (%d, %v), want (1, nil)", n, err)
	}

	if err := s.ResolveApproval(ctx, id, "call_1", `{"call_id":"call_1","approved":true}`); err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if n, err := s.WaitingApprovalCount(ctx); err != nil || n != 0 {
		t.Fatalf("批复后 = (%d, %v), want (0, nil)", n, err)
	}
}

// TestStore_WaitingApprovalCountRespectsContext 验证取消的 ctx 直接返回错误：
// 指标 scrape 带超时，存储实现不能无视它把抓取线程拖住。
func TestStore_WaitingApprovalCountRespectsContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := NewStore().WaitingApprovalCount(ctx); err == nil {
		t.Fatal("cancelled ctx must not be ignored")
	}
}
