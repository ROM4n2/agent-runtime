package metrics

// 本文件锁死 agent_tasks_waiting_approval 的口径（ADR-0027）：
// 它必须与 agent_tasks_pending 完全同构——scrape 时刻实时读装配层注入的数据源，
// 未装配不输出、读失败退化为 -1，而不是维护一份会与状态机漂移的镜像计数。

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// TestWaitingApprovalSourceExposedAsGauge 验证挂起审批数真的出现在 /metrics 上：
// 审批积压若不可见，排障者只会看到「并发没打满但任务不动」。
func TestWaitingApprovalSourceExposedAsGauge(t *testing.T) {
	SetWaitingApprovalSource(func(context.Context) (int64, error) { return 3, nil })
	t.Cleanup(func() { SetWaitingApprovalSource(nil) })

	body := scrape(t)
	if !strings.Contains(body, "# TYPE agent_tasks_waiting_approval gauge") {
		t.Fatalf("missing waiting_approval gauge declaration; got:\n%s", body)
	}
	if !strings.Contains(body, "agent_tasks_waiting_approval 3") {
		t.Fatalf("waiting_approval gauge value wrong; got:\n%s", body)
	}
}

// TestWaitingApprovalSourceErrorDegradesToUnknown 与 pending 同一降级语义：
// 存储故障时输出 -1（未知），整页仍 200，其余指标照常可见。
func TestWaitingApprovalSourceErrorDegradesToUnknown(t *testing.T) {
	SetWaitingApprovalSource(func(context.Context) (int64, error) {
		return 0, errors.New("store unavailable")
	})
	t.Cleanup(func() { SetWaitingApprovalSource(nil) })

	body := scrape(t)
	if !strings.Contains(body, "agent_tasks_waiting_approval -1") {
		t.Fatalf("failed source must degrade to -1 (unknown); got:\n%s", body)
	}
	if !strings.Contains(body, "agent_tasks_submitted") {
		t.Fatalf("other metrics lost when waiting_approval source failed; got:\n%s", body)
	}
}

// TestNoWaitingApprovalSourceOmitsGauge 验证未装配时不输出：
// 不跑 worker 的进程暴露一个恒为 0 的挂起数，会掩盖真实的审批积压。
func TestNoWaitingApprovalSourceOmitsGauge(t *testing.T) {
	SetWaitingApprovalSource(nil)
	body := scrape(t)
	if strings.Contains(body, "agent_tasks_waiting_approval") {
		t.Fatalf("gauge must be omitted when no source is wired; got:\n%s", body)
	}
}

// TestApprovalDecisionDoesNotMoveGauge 锁死「口径唯一」：
// 决议计数器不得顺手改写挂起数 gauge。镜像计数与实时数据源一旦并存，
// 同一指标就有两个真相，最常见的症状是把挂起数减成负数。
func TestApprovalDecisionDoesNotMoveGauge(t *testing.T) {
	SetWaitingApprovalSource(func(context.Context) (int64, error) { return 0, nil })
	t.Cleanup(func() { SetWaitingApprovalSource(nil) })

	IncApprovalDecision("reject")

	body := scrape(t)
	if !strings.Contains(body, "agent_approval_decisions_total") {
		t.Fatalf("decision counter missing; got:\n%s", body)
	}
	if !strings.Contains(body, "agent_tasks_waiting_approval 0") {
		t.Fatalf("gauge must stay at the store-derived value; got:\n%s", body)
	}
}
