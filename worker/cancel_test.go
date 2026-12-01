package worker

import (
	"agent-runtime/store"
	"context"
	"errors"
	"testing"
	"time"
)

func waitForStatus(t *testing.T, s store.TaskStore, id, want string, timeout time.Duration) store.Task {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		task, err := s.Get(id)
		if err == nil && task.Status == want {
			return task
		}
		if time.Now().After(deadline) {
			t.Fatalf("task %s did not reach status %q in %v (last=%+v, err=%v)", id, want, timeout, task, err)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestPool_CancelInFlightTask(t *testing.T) {
	s := store.NewStore()
	p := NewPool(1, 30*time.Second, s, cancellableChatter{delay: 10 * time.Second})
	p.Start()
	defer p.Stop()

	id := s.Create("long running task")
	if err := p.Enqueue(id); err != nil {
		t.Fatalf("enqueue: %v", err)
	}
	waitForStatus(t, s, id, store.StatusRunning, time.Second)

	if err := p.Cancel(id, "user_aborted"); err != nil {
		t.Fatalf("Cancel = %v, want nil", err)
	}

	task := waitForStatus(t, s, id, store.StatusFailed, 2*time.Second)
	if task.Error != "canceled: user_aborted" {
		t.Errorf("task.Error = %q, want %q", task.Error, "canceled: user_aborted")
	}

	// 任务已终态，句柄应已被清理：再次取消必须明确失败而非静默成功。
	if err := p.Cancel(id, "user_aborted"); !errors.Is(err, ErrTaskNotRunning) {
		t.Errorf("second Cancel = %v, want ErrTaskNotRunning", err)
	}
}

func TestPool_CancelUnknownTask(t *testing.T) {
	s := store.NewStore()
	p := NewPool(1, time.Second, s, fakeChatter{})

	if err := p.Cancel("nope", "user_aborted"); !errors.Is(err, ErrTaskNotRunning) {
		t.Errorf("Cancel unknown = %v, want ErrTaskNotRunning", err)
	}
}

func TestPool_CancelQueuedTaskNotYetRunning(t *testing.T) {
	s := store.NewStore()
	// size=1 但不启动 worker：任务只停留在队列，没有在飞句柄。
	p := NewPool(1, time.Second, s, fakeChatter{})
	id := s.Create("queued")
	if err := p.Enqueue(id); err != nil {
		t.Fatalf("enqueue: %v", err)
	}

	if err := p.Cancel(id, "user_aborted"); !errors.Is(err, ErrTaskNotRunning) {
		t.Errorf("Cancel queued = %v, want ErrTaskNotRunning", err)
	}
}

// TestPool_CancelRejectsWaitingApproval 锁死取消语义的边界（ADR-0027 决策 1）：
// waiting_approval 的任务没有在飞句柄，取消必须明确失败（API 层映射 409）。
// 放弃挂起任务的唯一入口是 POST /tasks/{id}/approve（approved=false,
// abort_on_reject=true）——若这里静默成功，状态机会出现第二条通往终态的路径，
// 而断点与决议仍留在库里，崩溃恢复时可能把已「取消」的任务翻回可执行态。
func TestPool_CancelRejectsWaitingApproval(t *testing.T) {
	p, s := newApprovalPool(t, 1, &approvalChatter{})

	id := s.Create("pending approval")
	if err := p.Enqueue(id); err != nil {
		t.Fatalf("enqueue: %v", err)
	}
	waitForStatus(t, s, id, store.StatusWaitingApproval, resumeTimeout)

	if err := p.Cancel(id, "user_aborted"); !errors.Is(err, ErrTaskNotRunning) {
		t.Fatalf("Cancel(waiting_approval) = %v, want ErrTaskNotRunning（API 映射 409）", err)
	}
	// 取消失败不得改动状态：任务仍在等审批，只能由 approve 入口推进。
	if task, err := s.Get(id); err != nil || task.Status != store.StatusWaitingApproval {
		t.Fatalf("status after cancel = %+v (err=%v), want %s", task, err, store.StatusWaitingApproval)
	}
}

func TestPool_EnqueueWaitBlocksUntilSpace(t *testing.T) {
	s := store.NewStore()
	// 设置容量为 1：第一个任务占满配额，第二个 EnqueueWait 必须等待。
	p := NewPool(1, time.Second, s, fakeChatter{})
	p.SetMaxQueueSize(1)

	id1 := s.Create("t1")
	if err := p.EnqueueWait(context.Background(), id1); err != nil {
		t.Fatalf("first EnqueueWait: %v", err)
	}

	id2 := s.Create("t2")
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if err := p.EnqueueWait(ctx, id2); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("second EnqueueWait = %v, want context.DeadlineExceeded", err)
	}
}

func TestPool_EnqueueWaitStopping(t *testing.T) {
	s := store.NewStore()
	p := NewPool(1, time.Second, s, fakeChatter{})
	p.stopping.Store(true)

	if err := p.EnqueueWait(context.Background(), "any"); !errors.Is(err, ErrQueueFull) {
		t.Errorf("EnqueueWait while stopping = %v, want ErrQueueFull", err)
	}
}

func TestWorker_WakesUpImmediatelyOnEnqueue(t *testing.T) {
	s := store.NewStore()
	p := NewPool(1, 30*time.Second, s, fakeChatter{})
	p.Start()
	defer p.Stop()

	// 等待 worker 启动进入空闲等待
	time.Sleep(10 * time.Millisecond)

	id := s.Create("wake-check")
	start := time.Now()
	if err := p.Enqueue(id); err != nil {
		t.Fatalf("enqueue: %v", err)
	}

	for {
		task, err := s.Get(id)
		if err == nil && task.Status != store.StatusPending {
			break
		}
		if time.Since(start) > 50*time.Millisecond {
			t.Fatalf("worker did not wake up immediately: took %v (expected < 50ms, backup timer is 100ms)", time.Since(start))
		}
		time.Sleep(1 * time.Millisecond)
	}
}
