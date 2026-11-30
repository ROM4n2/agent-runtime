package metrics

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"
)

func TestHandlerExposesCounters(t *testing.T) {
	// 干净环境：计一次提交、一次抢占、一次完成。
	// running 的入口是 IncClaimed（抢占），不是 IncSubmitted（提交入队）。
	IncSubmitted()
	IncClaimed()
	IncDone()

	rec := httptest.NewRecorder()
	Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	body := rec.Body.String()

	for _, want := range []string{
		"# TYPE agent_tasks_submitted counter",
		"agent_tasks_running 0",
		"# TYPE agent_tasks_done counter",
		"# TYPE agent_tasks_failed counter",
		"# TYPE agent_tasks_recovered counter",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("metrics body missing %q; got:\n%s", want, body)
		}
	}
}

func TestCounterMonotonic(t *testing.T) {
	before := testutil.ToFloat64(done)
	IncDone()
	if got := testutil.ToFloat64(done); got != before+1 {
		t.Fatalf("done counter = %v, want %v", got, before+1)
	}
}

// TestTaskDurationHistogramExposed 验证官方客户端的 histogram 与 status 标签
// 真正进入 exposition：这是手写文本格式给不了的 p95 基础。
func TestTaskDurationHistogramExposed(t *testing.T) {
	ObserveTaskDuration("done", 0.42)
	body := scrape(t)
	if !strings.Contains(body, "# TYPE agent_task_duration_seconds histogram") {
		t.Fatalf("missing histogram declaration; got:\n%s", body)
	}
	if !strings.Contains(body, `agent_task_duration_seconds_bucket{status="done"`) {
		t.Fatalf("missing status label on histogram; got:\n%s", body)
	}
}

// TestGovernanceCountersExposed 验证治理拦截在指标端点可见（ADR-0022）：
// 拦截若只写日志，运维无法证明规则在生效。
func TestGovernanceCountersExposed(t *testing.T) {
	beforeBudget := testutil.ToFloat64(budgetExceeded)
	beforeDenied := testutil.ToFloat64(toolDenied)
	IncBudgetExceeded()
	IncToolDenied()

	if testutil.ToFloat64(budgetExceeded) != beforeBudget+1 || testutil.ToFloat64(toolDenied) != beforeDenied+1 {
		t.Fatalf("governance counters not incremented")
	}

	rec := httptest.NewRecorder()
	Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	body := rec.Body.String()
	for _, want := range []string{
		"# TYPE agent_governance_budget_exceeded_total counter",
		"# TYPE agent_governance_tool_denied_total counter",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("metrics body missing %q; got:\n%s", want, body)
		}
	}
}

// TestIncRecoveredCountsRecoveriesOnly 验证崩溃恢复只增加 recovered 计数：
// 恢复的任务回到 pending 排队，其 running 由抢占时的 IncClaimed 计入。
// （旧语义曾在此直接 +running，导致重启后 running 虚高。）
func TestIncRecoveredCountsRecoveriesOnly(t *testing.T) {
	beforeRunning := testutil.ToFloat64(running)
	beforeRecovered := testutil.ToFloat64(recovered)

	IncRecovered(2)

	if got := testutil.ToFloat64(recovered); got != beforeRecovered+2 {
		t.Errorf("recovered = %v, want %v", got, beforeRecovered+2)
	}
	if got := testutil.ToFloat64(running); got != beforeRunning {
		t.Errorf("IncRecovered 不得改变 running：got %v, want %v", got, beforeRunning)
	}

	IncRecovered(0) // no-op，不得改变任何计数
	if got := testutil.ToFloat64(recovered); got != beforeRecovered+2 {
		t.Errorf("IncRecovered(0) changed recovered to %v", got)
	}
}
