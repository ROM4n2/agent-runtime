package store

// 本文件承载 P13 步骤级断点与人工审批（ADR-0027 决策 1/5）的内存实现。
//
// 为什么 CheckpointRecord 只存透明字符串而不解析模型消息：架构门禁里 store 的
// 允许内部依赖集为空（叶子包），一旦为了复用 llm.Message 而 import llm，
// 整条单向 DAG 就破了。编解码责任留在 worker/checkpoint.go。

import (
	"context"
	"time"
	"unicode/utf8"
)

// MaxApprovalPreviewBytes 是审批对外暴露的工具参数预览上限（ADR-0027 决策 6）。
// 预览会随 GET /tasks/{id} 序列化给调用方，必须硬性截断：
// 高危工具的参数可能整段携带用户隐私或令牌。
const MaxApprovalPreviewBytes = 512

// ApprovalSummary 是任务挂起等待审批时对外暴露的最小上下文。
// 只含调用标识、工具名与截断后的参数预览，绝不含上游响应体或密钥。
type ApprovalSummary struct {
	CallID           string `json:"call_id"`
	Tool             string `json:"tool"`
	ArgumentsPreview string `json:"arguments_preview,omitempty"`
}

// CheckpointRecord 是一次步骤级断点的持久化形态。
// PayloadJSON / DecisionJSON 是不透明字节串，由 worker 层负责编解码。
type CheckpointRecord struct {
	TaskID        string
	Step          int
	PayloadJSON   string
	PendingCallID string
	PendingTool   string
	PendingArgs   string
	DecisionJSON  string
	UpdatedAt     time.Time
}

// CheckpointStore 是断点与审批状态机的持久化契约。
//
// 与 SessionStore 同一手法：独立接口 + 类型断言启用，避免把所有 TaskStore
// 实现（含测试桩）一次性扩张成必须实现断点的胖接口。
type CheckpointStore interface {
	SaveCheckpoint(ctx context.Context, rec CheckpointRecord) error
	LoadCheckpoint(ctx context.Context, taskID string) (CheckpointRecord, bool, error)
	DeleteCheckpoint(ctx context.Context, taskID string) error
	// SuspendForApproval 在单事务内保存断点并把任务从非终态迁移为 waiting_approval。
	SuspendForApproval(ctx context.Context, rec CheckpointRecord) error
	// ResolveApproval 在单事务内 CAS 校验 waiting_approval 与 callID，
	// 写入 decisionJSON 并切回 pending。状态或 callID 不匹配返回 ErrConflict，
	// 任务不存在返回 ErrNotFound。
	ResolveApproval(ctx context.Context, taskID, callID, decisionJSON string) error
}

// ArgsPreview 把工具参数截断为可对外暴露的预览。
//
// 按字节截断但回退到 rune 边界：切出半个 UTF-8 字符会让下游 JSON 出现
// 非法字节，客户端解析直接失败。
func ArgsPreview(args string) string {
	if len(args) <= MaxApprovalPreviewBytes {
		return args
	}
	cutoff := MaxApprovalPreviewBytes
	for cutoff > 0 && !utf8.RuneStart(args[cutoff]) {
		cutoff--
	}
	return args[:cutoff]
}

// approvalSummary 由断点记录构造对外预览，两条后端共用同一口径。
func approvalSummary(rec CheckpointRecord) *ApprovalSummary {
	return &ApprovalSummary{
		CallID:           rec.PendingCallID,
		Tool:             rec.PendingTool,
		ArgumentsPreview: ArgsPreview(rec.PendingArgs),
	}
}

// SaveCheckpoint 覆盖写入（或首次落盘）指定任务的断点。
func (s *Store) SaveCheckpoint(ctx context.Context, rec CheckpointRecord) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.putCheckpointLocked(rec)
	return nil
}

// putCheckpointLocked 写入断点并补默认时间戳；调用方必须持锁。
func (s *Store) putCheckpointLocked(rec CheckpointRecord) {
	if s.checkpoints == nil {
		s.checkpoints = make(map[string]CheckpointRecord)
	}
	if rec.UpdatedAt.IsZero() {
		rec.UpdatedAt = time.Now().UTC()
	} else {
		rec.UpdatedAt = rec.UpdatedAt.UTC()
	}
	s.checkpoints[rec.TaskID] = rec
}

// LoadCheckpoint 读取断点；不存在时返回 (零值, false, nil)——「无断点」是正常状态，
// 不是错误，调用方据此退化为从头执行。
func (s *Store) LoadCheckpoint(ctx context.Context, taskID string) (CheckpointRecord, bool, error) {
	if err := ctx.Err(); err != nil {
		return CheckpointRecord{}, false, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, ok := s.checkpoints[taskID]
	return rec, ok, nil
}

// DeleteCheckpoint 删除断点。缺失视为成功：终态清理路径可能被重复触发，
// 让「已清理」变成错误只会制造无意义的噪声日志。
func (s *Store) DeleteCheckpoint(ctx context.Context, taskID string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.checkpoints, taskID)
	return nil
}

// SuspendForApproval 保存断点并把任务挂起为 waiting_approval。
// 终态任务不可再挂起：那等于把已完成的结果重新拉回可执行态。
func (s *Store) SuspendForApproval(ctx context.Context, rec CheckpointRecord) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	task, ok := s.tasks[rec.TaskID]
	if !ok {
		return ErrNotFound
	}
	if task.Status != StatusPending && task.Status != StatusRunning {
		return ErrConflict
	}

	s.putCheckpointLocked(rec)
	task.Status = StatusWaitingApproval
	task.PendingApproval = approvalSummary(rec)
	s.tasks[rec.TaskID] = task
	return nil
}

// ResolveApproval 按 call_id 做 CAS 决议：只有此刻确实挂起、且 call_id 匹配的那一次
// 审批能被消费。并发的重复提交必然只有一个成功，其余返回 ErrConflict。
func (s *Store) ResolveApproval(ctx context.Context, taskID, callID, decisionJSON string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	task, ok := s.tasks[taskID]
	if !ok {
		return ErrNotFound
	}
	if task.Status != StatusWaitingApproval {
		return ErrConflict
	}
	rec, ok := s.checkpoints[taskID]
	if !ok || rec.PendingCallID != callID {
		return ErrConflict
	}

	// 决议消费后清空 pending_*：断点转为「可续跑」形态，崩溃后能按 pending 重灌。
	rec.DecisionJSON = decisionJSON
	rec.PendingCallID = ""
	rec.PendingTool = ""
	rec.PendingArgs = ""
	s.putCheckpointLocked(rec)

	task.Status = StatusPending
	task.PendingApproval = nil
	s.tasks[taskID] = task
	return nil
}

// recoverRunningLocked 尝试把僵尸 running 任务按断点回退为 pending。
// 返回 true 表示已按断点重置，调用方应把它放进待重灌列表。
// 审批挂起中的断点（pending_call_id 非空）不可续跑：它还在等人，
// 重置为 pending 会让 worker 再跑一遍并再次挂起，白烧一次 LLM 调用。
func (s *Store) recoverRunningLocked(_ context.Context, id string) bool {
	rec, ok := s.checkpoints[id]
	if !ok || rec.PendingCallID != "" {
		return false
	}
	task := s.tasks[id]
	task.Status = StatusPending
	task.Error = ""
	s.tasks[id] = task
	return true
}
