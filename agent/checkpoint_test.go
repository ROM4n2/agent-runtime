package agent

// 本文件覆盖 P13 的工具审批契约与步骤级断点续跑（ADR-0027 决策 2/3/4）。
// 核心不变式：一轮内已执行完的工具，在「挂起 → 人工批复 → 续跑」后绝不重跑。

import (
	"agent-runtime/agent/tool"
	"agent-runtime/llm"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

// countingTool 记录被调用次数的最小工具；requires 决定它是否实现审批契约。
type countingTool struct {
	name     string
	result   string
	requires bool
	calls    int
}

func (c *countingTool) Spec() llm.Tool {
	return llm.Tool{
		Type:     "function",
		Function: llm.FunctionSpec{Name: c.name, Description: c.name, Parameters: map[string]any{"type": "object"}},
	}
}

func (c *countingTool) Execute(ctx context.Context, args json.RawMessage) (string, error) {
	c.calls++
	return c.result, nil
}

// RequiresApproval 让该工具满足 tool.ApprovalClassifier（declared 轨道）。
func (c *countingTool) RequiresApproval() bool { return c.requires }

// call 构造一个工具调用。
func call(id, name, args string) llm.ToolCall {
	return llm.ToolCall{ID: id, Type: "function", Function: llm.ToolCallFn{Name: name, Arguments: args}}
}

// turnWithCalls 构造一轮含多个工具调用的 AssistantTurn。
func turnWithCalls(calls ...llm.ToolCall) *llm.AssistantTurn {
	return &llm.AssistantTurn{Content: "calling tools", ToolCalls: calls}
}

// approvalFixture 装配「calculate 已执行、write_action 待审批」的挂起现场。
type approvalFixture struct {
	reg   *tool.Registry
	calc  *countingTool
	write *countingTool
}

func newApprovalFixture() *approvalFixture {
	f := &approvalFixture{
		reg:   tool.NewRegistry(),
		calc:  &countingTool{name: "calculate", result: "42"},
		write: &countingTool{name: "write_action", result: "written", requires: true},
	}
	f.reg.Register(f.calc)
	f.reg.Register(f.write)
	return f
}

// suspendOnWriteAction 跑第一段：同轮 [calculate, write_action]，期望在 write_action 上挂起。
func suspendOnWriteAction(t *testing.T, f *approvalFixture) (*ApprovalRequiredError, []Checkpoint) {
	t.Helper()
	var checkpoints []Checkpoint
	fc := &fakeChatter{turns: []*llm.AssistantTurn{
		turnWithCalls(call("call_1", "calculate", `{"a":1}`), call("call_2", "write_action", `{"row":1}`)),
	}}
	_, err := RunWithOptions(context.Background(), fc, "go", f.reg, nil, RunOptions{
		OnCheckpoint: func(cp Checkpoint) { checkpoints = append(checkpoints, cp) },
	})
	var are *ApprovalRequiredError
	if !errors.As(err, &are) {
		t.Fatalf("run error = %v, want *ApprovalRequiredError", err)
	}
	return are, checkpoints
}

// toolMessages 返回消息流里所有 role=tool 的条目（按出现顺序）。
func toolMessages(msgs []llm.Message) []llm.Message {
	var out []llm.Message
	for _, m := range msgs {
		if m.Role == "tool" {
			out = append(out, m)
		}
	}
	return out
}

func TestRun_SuspendsOnApprovalWithPartialCheckpoint(t *testing.T) {
	f := newApprovalFixture()
	are, checkpoints := suspendOnWriteAction(t, f)

	if are.CallID != "call_2" || are.ToolName != "write_action" {
		t.Fatalf("approval = %s/%s, want call_2/write_action", are.CallID, are.ToolName)
	}
	// 断点必须精确停在「已执行 calculate、未执行 write_action」这一刻。
	if f.calc.calls != 1 || f.write.calls != 0 {
		t.Fatalf("calls calculate=%d write_action=%d, want 1/0", f.calc.calls, f.write.calls)
	}
	if len(are.Checkpoint.PendingCalls) != 1 || are.Checkpoint.PendingCalls[0].ID != "call_2" {
		t.Fatalf("pending calls = %+v, want exactly call_2", are.Checkpoint.PendingCalls)
	}
	if are.Checkpoint.Step != 0 || are.Checkpoint.ToolCalls != 1 {
		t.Fatalf("checkpoint step/toolcalls = %d/%d, want 0/1", are.Checkpoint.Step, are.Checkpoint.ToolCalls)
	}
	// calculate 的结果必须在断点消息流里，否则续跑会重跑它。
	tools := toolMessages(are.Checkpoint.Turns)
	if len(tools) != 1 || tools[0].ToolCallID != "call_1" || tools[0].Content != "42" {
		t.Fatalf("checkpoint tool messages = %+v, want only call_1/42", tools)
	}
	// 挂起不是「步骤完成」：此刻不得回调完成态断点，否则会覆盖掉待执行调用。
	if len(checkpoints) != 0 {
		t.Fatalf("OnCheckpoint called %d times on suspend, want 0", len(checkpoints))
	}
}

func TestRun_ResumeExecutesOnlyPendingCall(t *testing.T) {
	f := newApprovalFixture()
	are, _ := suspendOnWriteAction(t, f)

	var checkpoints []Checkpoint
	fc := &fakeChatter{turns: []*llm.AssistantTurn{{Content: "final answer"}}}
	out, err := RunWithOptions(context.Background(), fc, "go", f.reg, nil, RunOptions{
		InitialCheckpoint: &are.Checkpoint,
		Decision:          &ApprovalDecision{CallID: "call_2", Approved: true},
		OnCheckpoint:      func(cp Checkpoint) { checkpoints = append(checkpoints, cp) },
	})
	if err != nil {
		t.Fatalf("resume: %v", err)
	}
	if out != "final answer" {
		t.Fatalf("resume output = %q, want 'final answer'", out)
	}
	// 承重墙：calculate 全程只执行 1 次（挂起前），续跑不得重放。
	if f.calc.calls != 1 || f.write.calls != 1 {
		t.Fatalf("calls calculate=%d write_action=%d after resume, want 1/1", f.calc.calls, f.write.calls)
	}
	// 续跑后上游收到的消息流里，call_1 的 tool 结果与 call_2 的结果都必须在场。
	first := toolMessages(fc.receivedMsgs[0])
	if len(first) != 2 || first[0].ToolCallID != "call_1" || first[1].ToolCallID != "call_2" {
		t.Fatalf("resumed turns tool order = %+v, want call_1 then call_2", first)
	}
	// 该轮整体完成后才回调断点，且 Step 已推进到下一轮。
	if len(checkpoints) != 1 || checkpoints[0].Step != 1 || len(checkpoints[0].PendingCalls) != 0 {
		t.Fatalf("checkpoints = %+v, want one completed step 1", checkpoints)
	}
}

func TestRun_RejectAsMessageFeedsModel(t *testing.T) {
	f := newApprovalFixture()
	are, _ := suspendOnWriteAction(t, f)

	fc := &fakeChatter{turns: []*llm.AssistantTurn{{Content: "gave up on write"}}}
	out, err := RunWithOptions(context.Background(), fc, "go", f.reg, nil, RunOptions{
		InitialCheckpoint: &are.Checkpoint,
		Decision:          &ApprovalDecision{CallID: "call_2", Approved: false, Reason: "too risky"},
	})
	if err != nil {
		t.Fatalf("reject-as-message: %v", err)
	}
	if out != "gave up on write" {
		t.Fatalf("output = %q", out)
	}
	if f.write.calls != 0 {
		t.Fatalf("rejected tool executed %d times, want 0", f.write.calls)
	}
	tools := toolMessages(fc.receivedMsgs[0])
	if len(tools) != 2 {
		t.Fatalf("tool messages = %+v, want 2 (call_1 result + rejection)", tools)
	}
	last := tools[1]
	if last.ToolCallID != "call_2" || !strings.HasPrefix(last.Content, "error: tool call rejected by user") {
		t.Fatalf("rejection message = %+v, want tool rejection for call_2", last)
	}
	if !strings.Contains(last.Content, "too risky") {
		t.Fatalf("rejection message %q lost the reason", last.Content)
	}
}

func TestRun_RejectAbortOnReject(t *testing.T) {
	f := newApprovalFixture()
	are, _ := suspendOnWriteAction(t, f)

	_, err := RunWithOptions(context.Background(), &fakeChatter{}, "go", f.reg, nil, RunOptions{
		InitialCheckpoint: &are.Checkpoint,
		Decision:          &ApprovalDecision{CallID: "call_2", Approved: false, AbortOnReject: true},
	})
	if !errors.Is(err, ErrApprovalRejected) {
		t.Fatalf("error = %v, want ErrApprovalRejected", err)
	}
	if f.write.calls != 0 {
		t.Fatalf("rejected tool executed %d times, want 0", f.write.calls)
	}
}

// TestRun_AllowlistBeforeApproval 锁死判定优先级：白名单拒绝先于审批，
// 否则提示注入者可以用高危工具刷爆人工审批队列（ADR-0027 决策 2）。
func TestRun_AllowlistBeforeApproval(t *testing.T) {
	f := newApprovalFixture()
	fc := &fakeChatter{turns: []*llm.AssistantTurn{
		turnWithCalls(call("call_1", "write_action", "{}")),
	}}
	_, err := RunWithOptions(context.Background(), fc, "go", f.reg, nil, RunOptions{
		Limits: Limits{AllowedTools: []string{"calculate"}},
	})
	if !errors.Is(err, ErrToolNotAllowed) {
		t.Fatalf("error = %v, want ErrToolNotAllowed", err)
	}
	var are *ApprovalRequiredError
	if errors.As(err, &are) {
		t.Fatal("allowlist denial must not enter the approval flow")
	}
}

// TestRun_ConfigForcedApproval 验证配置兜底轨道：工具自己不声明风险，
// 运维用 ApprovalTools 名单强制审批同样生效（外部 MCP 工具的接入方式）。
func TestRun_ConfigForcedApproval(t *testing.T) {
	f := newApprovalFixture()
	f.write.requires = false // 关掉声明轨道，只留配置名单
	fc := &fakeChatter{turns: []*llm.AssistantTurn{
		turnWithCalls(call("call_9", "write_action", "{}")),
	}}
	_, err := RunWithOptions(context.Background(), fc, "go", f.reg, nil, RunOptions{
		ApprovalTools: map[string]bool{"write_action": true},
	})
	var are *ApprovalRequiredError
	if !errors.As(err, &are) {
		t.Fatalf("error = %v, want *ApprovalRequiredError", err)
	}
	if are.CallID != "call_9" || f.write.calls != 0 {
		t.Fatalf("call_id/calls = %s/%d, want call_9/0", are.CallID, f.write.calls)
	}
}

// TestRun_ResumeSuspendsAgainOnNextRiskyCall 覆盖一轮多高危工具的二次挂起：
// 批准第一个后，第二个仍必须重新走审批，不能因「已进入续跑」而放行。
func TestRun_ResumeSuspendsAgainOnNextRiskyCall(t *testing.T) {
	reg := tool.NewRegistry()
	first := &countingTool{name: "write_a", result: "a", requires: true}
	second := &countingTool{name: "write_b", result: "b", requires: true}
	reg.Register(first)
	reg.Register(second)

	fc := &fakeChatter{turns: []*llm.AssistantTurn{
		turnWithCalls(call("call_a", "write_a", "{}"), call("call_b", "write_b", "{}")),
	}}
	_, err := RunWithOptions(context.Background(), fc, "go", reg, nil, RunOptions{})
	var are *ApprovalRequiredError
	if !errors.As(err, &are) || are.CallID != "call_a" {
		t.Fatalf("first suspend = %v, want call_a", err)
	}

	_, err = RunWithOptions(context.Background(), &fakeChatter{}, "go", reg, nil, RunOptions{
		InitialCheckpoint: &are.Checkpoint,
		Decision:          &ApprovalDecision{CallID: "call_a", Approved: true},
	})
	var again *ApprovalRequiredError
	if !errors.As(err, &again) {
		t.Fatalf("second run = %v, want another *ApprovalRequiredError", err)
	}
	if again.CallID != "call_b" {
		t.Fatalf("second approval call = %s, want call_b", again.CallID)
	}
	if first.calls != 1 || second.calls != 0 {
		t.Fatalf("calls write_a=%d write_b=%d, want 1/0", first.calls, second.calls)
	}
	if len(again.Checkpoint.PendingCalls) != 1 || again.Checkpoint.PendingCalls[0].ID != "call_b" {
		t.Fatalf("second checkpoint pending = %+v, want [call_b]", again.Checkpoint.PendingCalls)
	}
}

// TestRun_CheckpointAfterCompletedStep 验证正常步骤也会落断点：
// 这是崩溃恢复能停在第 N 步而不是第 0 步的前提（ADR-0027 决策 3）。
func TestRun_CheckpointAfterCompletedStep(t *testing.T) {
	f := newApprovalFixture()
	fc := &fakeChatter{turns: []*llm.AssistantTurn{
		turnWithCalls(call("call_1", "calculate", "{}")),
		{Content: "done"},
	}}
	var checkpoints []Checkpoint
	if _, err := RunWithOptions(context.Background(), fc, "go", f.reg, nil, RunOptions{
		OnCheckpoint: func(cp Checkpoint) { checkpoints = append(checkpoints, cp) },
	}); err != nil {
		t.Fatalf("run: %v", err)
	}
	if len(checkpoints) != 1 {
		t.Fatalf("checkpoints = %d, want 1", len(checkpoints))
	}
	cp := checkpoints[0]
	if cp.Step != 1 || cp.ToolCalls != 1 || len(cp.PendingCalls) != 0 {
		t.Fatalf("checkpoint = %+v, want step 1 with no pending calls", cp)
	}
	if tools := toolMessages(cp.Turns); len(tools) != 1 || tools[0].ToolCallID != "call_1" {
		t.Fatalf("checkpoint turns = %+v, want the completed call_1 result", tools)
	}
}

// TestRunner_SnapshotIsDeepCopied 防止断点随执行过程漂移：
// 快照若与循环共享底层数组，后续 append 会污染已经交付出去的断点。
func TestRunner_SnapshotIsDeepCopied(t *testing.T) {
	r := &runner{
		turns:     []llm.Message{{Role: "user", Content: "original"}},
		step:      2,
		toolCalls: 3,
	}
	cp := r.snapshot([]llm.ToolCall{call("call_x", "write_action", "{}")})

	r.turns[0].Content = "mutated"
	r.turns = append(r.turns, llm.Message{Role: "tool", Content: "late"})

	if cp.Turns[0].Content != "original" {
		t.Fatal("snapshot shares the message slice with the live run")
	}
	if len(cp.Turns) != 1 {
		t.Fatalf("snapshot turns = %d, want 1", len(cp.Turns))
	}
	if cp.Step != 2 || cp.ToolCalls != 3 || cp.PendingCalls[0].ID != "call_x" {
		t.Fatalf("snapshot = %+v, want step 2 / toolcalls 3 / call_x pending", cp)
	}
}
