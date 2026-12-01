package worker

// 本文件承载 worker 与断点/人工审批之间的桥接（ADR-0027 决策 3/5/6）。
//
// 分三层职责：agent 只产出/消费结构化断点，store 只存透明字符串，
// 编解码与状态协调全部落在这里——这样 agent 不需要 import store，
// store 也不需要 import llm，两个方向的行数预算与 DAG 门禁同时成立。

import (
	"agent-runtime/agent"
	"agent-runtime/metrics"
	"agent-runtime/store"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"time"
)

// SetCheckpointStore 注入断点存储（ADR-0027）。与 SetLimits 同一纪律：
// 必须在 Start 之前完成装配，否则在飞任务看不到断点，会整单重跑。
func (p *Pool) SetCheckpointStore(cps store.CheckpointStore) { p.checkpoints = cps }

// SetApprovalTools 注入强制审批的工具名（配置项 approval_required_tools）。
// 转成 map 是为了让 agent 侧的判定 O(1)：这一步在每次工具调用上都要跑。
func (p *Pool) SetApprovalTools(names []string) {
	if len(names) == 0 {
		p.approvalTools = nil
		return
	}
	set := make(map[string]bool, len(names))
	for _, name := range names {
		set[name] = true
	}
	p.approvalTools = set
}

// resumeState 是一次续跑所需的断点与人工决议。
type resumeState struct {
	checkpoint *agent.Checkpoint
	decision   *agent.ApprovalDecision
}

// loadResumeState 读取并解码断点。无断点、存储未装配或解码失败都退化为「从头执行」：
// 断点是恢复优化，不是任务正确性的前提；卡在一个无法解析的断点上比重跑更糟。
func (p *Pool) loadResumeState(ctx context.Context, taskID string) resumeState {
	if p.checkpoints == nil {
		return resumeState{}
	}
	rec, ok, err := p.checkpoints.LoadCheckpoint(ctx, taskID)
	if err != nil {
		slog.Warn("worker: load checkpoint failed", "task_id", taskID, "error", err)
		return resumeState{}
	}
	if !ok {
		return resumeState{}
	}
	var cp agent.Checkpoint
	if err := json.Unmarshal([]byte(rec.PayloadJSON), &cp); err != nil {
		slog.Warn("worker: decode checkpoint failed", "task_id", taskID, "error", err)
		return resumeState{}
	}
	state := resumeState{checkpoint: &cp}
	if rec.DecisionJSON == "" {
		return state
	}
	var dec agent.ApprovalDecision
	if err := json.Unmarshal([]byte(rec.DecisionJSON), &dec); err != nil {
		slog.Warn("worker: decode approval decision failed", "task_id", taskID, "error", err)
		return state
	}
	state.decision = &dec
	return state
}

// checkpointSink 返回把步骤断点落盘的 OnCheckpoint 回调；未装配存储时返回 nil，
// agent 侧据此完全跳过断点开销（零值 = 不启用）。
func (p *Pool) checkpointSink(taskID string) func(agent.Checkpoint) {
	if p.checkpoints == nil {
		return nil
	}
	return func(cp agent.Checkpoint) { p.saveStepCheckpoint(taskID, cp) }
}

// saveStepCheckpoint 落一份「无待执行调用」的步骤断点。
// 失败只告警不中断任务：断点写不进去最多是崩溃后重跑，不该让业务结果失败。
func (p *Pool) saveStepCheckpoint(taskID string, cp agent.Checkpoint) {
	payload, err := json.Marshal(cp)
	if err != nil {
		slog.Warn("worker: marshal checkpoint failed", "task_id", taskID, "error", err)
		return
	}
	rec := store.CheckpointRecord{
		TaskID:      taskID,
		Step:        cp.Step,
		PayloadJSON: string(payload),
		UpdatedAt:   time.Now().UTC(),
	}
	if err := p.checkpoints.SaveCheckpoint(context.Background(), rec); err != nil {
		slog.Warn("worker: save checkpoint failed", "task_id", taskID, "error", err)
	}
}

// handleApprovalSuspend 把任务挂起为 waiting_approval：单事务落盘断点 + 状态迁移。
//
// 只有落盘成功后才让出 worker 槽位（metrics.IncApprovalRequested 内部把 running -1），
// 这样 gauge 与真实状态严格一致：挂起失败时调用方仍走 IncFailed 的对称路径。
func (p *Pool) handleApprovalSuspend(ctx context.Context, taskID string, are *agent.ApprovalRequiredError) error {
	if p.checkpoints == nil {
		// 没装配断点存储就没法挂起：静默挂起会留下一个永远没人唤醒的任务。
		return errors.New("checkpoint store is not configured")
	}
	payload, err := json.Marshal(are.Checkpoint)
	if err != nil {
		return err
	}
	rec := store.CheckpointRecord{
		TaskID:        taskID,
		Step:          are.Checkpoint.Step,
		PayloadJSON:   string(payload),
		PendingCallID: are.CallID,
		PendingTool:   are.ToolName,
		// 预览在入库前就截断：断点表不该成为高危工具参数的长期副本。
		PendingArgs: store.ArgsPreview(are.Arguments),
		UpdatedAt:   time.Now().UTC(),
	}
	if err := p.checkpoints.SuspendForApproval(ctx, rec); err != nil {
		return err
	}
	metrics.IncApprovalRequested()
	slog.Info("worker: task suspended for approval",
		"task_id", taskID, "call_id", are.CallID, "tool", are.ToolName, "step", are.Checkpoint.Step)
	return nil
}

// completeTerminal 是写终态的唯一出口：先删断点，再走 store.Complete。
//
// 顺序不能反：先删后写，最坏留下「无断点的终态任务」；反过来会留下
// 「有断点的 done 任务」，崩溃恢复时可能被误判成可续跑而翻回 pending。
// 删除用 Background ctx：取消/超时路径同样必须清理，否则断点会随任务泄漏。
func (p *Pool) completeTerminal(id, result string, taskErr error) {
	if p.checkpoints != nil {
		if dErr := p.checkpoints.DeleteCheckpoint(context.Background(), id); dErr != nil {
			slog.Warn("worker: delete checkpoint failed", "task_id", id, "error", dErr)
		}
	}
	if cErr := p.tasks.Complete(id, result, taskErr); cErr != nil {
		slog.Error("worker: task complete failed", "task_id", id, "error", cErr)
	}
}
