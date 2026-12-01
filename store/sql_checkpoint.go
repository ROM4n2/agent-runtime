package store

// 本文件承载 P13 断点与审批状态机的 SQLite 实现（ADR-0027 决策 1/5/6）。
//
// 挂起与批复都必须是「断点 + 任务状态」的单事务变更：拆成两条独立写语句时，
// 进程在中间崩溃会留下「已挂起但没有断点」或「有决议却还在 waiting_approval」
// 这类无法自愈的半截状态。

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// checkpointSchema 建立步骤级断点表。task_id 即主键：一个任务同一时刻只有一个
// 有效断点，新断点覆盖旧断点比追加版本更简单，也更贴合「原地续跑」语义。
const checkpointSchema = `
CREATE TABLE IF NOT EXISTS task_checkpoints (
    task_id         TEXT PRIMARY KEY,
    step            INTEGER NOT NULL DEFAULT 0,
    payload_json    TEXT NOT NULL DEFAULT '',
    pending_call_id TEXT NOT NULL DEFAULT '',
    pending_tool    TEXT NOT NULL DEFAULT '',
    pending_args    TEXT NOT NULL DEFAULT '',
    decision_json   TEXT NOT NULL DEFAULT '',
    updated_at      DATETIME NOT NULL
)`

// upsertCheckpointSQL 是幂等写入：同一步骤重复落盘（或恢复后再次挂起）只覆盖既有行。
const upsertCheckpointSQL = `
INSERT INTO task_checkpoints
    (task_id, step, payload_json, pending_call_id, pending_tool, pending_args, decision_json, updated_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(task_id) DO UPDATE SET
    step            = excluded.step,
    payload_json    = excluded.payload_json,
    pending_call_id = excluded.pending_call_id,
    pending_tool    = excluded.pending_tool,
    pending_args    = excluded.pending_args,
    decision_json   = excluded.decision_json,
    updated_at      = excluded.updated_at`

// checkpointQueryer 抽象 *sql.DB 与 *sql.Tx 的公共查询面：
// 断点读写既要能独立执行（不加事务），也要能挂在 Suspend/Resolve 的事务里。
type checkpointQueryer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// initCheckpointSchema 初始化断点表；在 NewSQLStore 中紧随会话表之后调用。
func initCheckpointSchema(db *sql.DB) error {
	if _, err := db.Exec(checkpointSchema); err != nil {
		return fmt.Errorf("sqlstore: init task_checkpoints: %w", err)
	}
	return nil
}

// SaveCheckpoint 覆盖写入断点。写操作走 mu 串行化，与 Complete 同一纪律。
func (s *SQLStore) SaveCheckpoint(ctx context.Context, rec CheckpointRecord) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return upsertCheckpoint(ctx, s.db, rec)
}

// upsertCheckpoint 归一化时间戳后写入断点。
func upsertCheckpoint(ctx context.Context, q checkpointQueryer, rec CheckpointRecord) error {
	updated := rec.UpdatedAt
	if updated.IsZero() {
		updated = time.Now().UTC()
	} else {
		updated = updated.UTC()
	}
	if _, err := q.ExecContext(ctx, upsertCheckpointSQL,
		rec.TaskID, rec.Step, rec.PayloadJSON,
		rec.PendingCallID, rec.PendingTool, rec.PendingArgs, rec.DecisionJSON, updated,
	); err != nil {
		return fmt.Errorf("sqlstore: save checkpoint: %w", err)
	}
	return nil
}

// LoadCheckpoint 读取断点；不存在返回 (零值, false, nil)。读不加 mu：WAL 下读可并发。
func (s *SQLStore) LoadCheckpoint(ctx context.Context, taskID string) (CheckpointRecord, bool, error) {
	if err := ctx.Err(); err != nil {
		return CheckpointRecord{}, false, err
	}
	return loadCheckpoint(ctx, s.db, taskID)
}

// loadCheckpoint 是 db/tx 两条路径共用的一次读。
func loadCheckpoint(ctx context.Context, q checkpointQueryer, taskID string) (CheckpointRecord, bool, error) {
	var rec CheckpointRecord
	err := q.QueryRowContext(ctx,
		`SELECT task_id, step, payload_json, pending_call_id, pending_tool, pending_args, decision_json, updated_at
		  FROM task_checkpoints WHERE task_id = ?`, taskID,
	).Scan(&rec.TaskID, &rec.Step, &rec.PayloadJSON, &rec.PendingCallID,
		&rec.PendingTool, &rec.PendingArgs, &rec.DecisionJSON, &rec.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return CheckpointRecord{}, false, nil
	}
	if err != nil {
		return CheckpointRecord{}, false, err
	}
	rec.UpdatedAt = rec.UpdatedAt.UTC()
	return rec, true, nil
}

// DeleteCheckpoint 删除断点；缺失视为成功（终态清理可能被重复触发）。
func (s *SQLStore) DeleteCheckpoint(ctx context.Context, taskID string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, err := s.db.ExecContext(ctx, "DELETE FROM task_checkpoints WHERE task_id = ?", taskID); err != nil {
		return fmt.Errorf("sqlstore: delete checkpoint: %w", err)
	}
	return nil
}

// SuspendForApproval 单事务内落盘断点并把任务迁移为 waiting_approval。
func (s *SQLStore) SuspendForApproval(ctx context.Context, rec CheckpointRecord) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback() // 已 Commit 后返回 ErrTxDone，可安全忽略

	var status string
	err = tx.QueryRowContext(ctx, "SELECT status FROM tasks WHERE id = ?", rec.TaskID).Scan(&status)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	if status != StatusPending && status != StatusRunning {
		return ErrConflict
	}
	if err := upsertCheckpoint(ctx, tx, rec); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "UPDATE tasks SET status = ? WHERE id = ? AND status IN (?, ?)",
		StatusWaitingApproval, rec.TaskID, StatusPending, StatusRunning); err != nil {
		return err
	}
	return tx.Commit()
}

// ResolveApproval 单事务内 CAS 消费一次审批决议。
//
// 清空 pending_call_id 是有意为之：决议已落进 decision_json，断点由此转为
// 「可续跑」形态，进程在续跑途中崩溃也能被 RecoverTasks 重置回 pending 而不丢审批。
func (s *SQLStore) ResolveApproval(ctx context.Context, taskID, callID, decisionJSON string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	var status string
	err = tx.QueryRowContext(ctx, "SELECT status FROM tasks WHERE id = ?", taskID).Scan(&status)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	if status != StatusWaitingApproval {
		return ErrConflict
	}
	rec, ok, err := loadCheckpoint(ctx, tx, taskID)
	if err != nil {
		return err
	}
	if !ok || rec.PendingCallID != callID {
		return ErrConflict
	}
	if _, err := tx.ExecContext(ctx,
		"UPDATE task_checkpoints SET decision_json = ?, pending_call_id = '', pending_tool = '', pending_args = '', updated_at = ? WHERE task_id = ?",
		decisionJSON, time.Now().UTC(), taskID,
	); err != nil {
		return err
	}
	res, err := tx.ExecContext(ctx, "UPDATE tasks SET status = ? WHERE id = ? AND status = ?",
		StatusPending, taskID, StatusWaitingApproval)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrConflict
	}
	return tx.Commit()
}

// attachPendingApproval 给 waiting_approval 任务的对外副本补上审批上下文。
// 从断点派生而不是给 tasks 加列：审批上下文天然属于断点，加列会制造两处真相。
func (s *SQLStore) attachPendingApproval(t *Task) {
	rec, ok, err := s.LoadCheckpoint(context.Background(), t.ID)
	if err != nil || !ok {
		return
	}
	t.PendingApproval = approvalSummary(rec)
}

// recoverRunningTasks 把僵尸 running 任务分流（ADR-0027 决策 6）：
// 有可续跑断点（pending_call_id 为空）的回到 pending 由调用方重灌，
// 其余维持「进程非正常死亡 → failed」的旧语义。
// 返回需要重灌的 ID 列表与被标记失败的数量。
func recoverRunningTasks(ctx context.Context, tx *sql.Tx) ([]string, int, error) {
	rows, err := tx.QueryContext(ctx, "SELECT id FROM tasks WHERE status = ? ORDER BY id ASC", StatusRunning)
	if err != nil {
		return nil, 0, err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, 0, err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, 0, err
	}
	rows.Close()

	var resumed []string
	failed := 0
	for _, id := range ids {
		rec, ok, err := loadCheckpoint(ctx, tx, id)
		if err != nil {
			return nil, 0, err
		}
		if ok && rec.PendingCallID == "" {
			if _, err := tx.ExecContext(ctx, "UPDATE tasks SET status = ? WHERE id = ?", StatusPending, id); err != nil {
				return nil, 0, err
			}
			resumed = append(resumed, id)
			continue
		}
		if _, err := tx.ExecContext(ctx, "UPDATE tasks SET status = ?, error = ? WHERE id = ?",
			StatusFailed, ErrMsgServerRestart, id); err != nil {
			return nil, 0, err
		}
		failed++
	}
	return resumed, failed, nil
}

// mergeSortedPending 归并两个已排序的 ID 列表，保持 RecoverTasks 的 FIFO 契约
// （UUIDv7 字典序即时序，重灌顺序错乱会让「最老的任务」被饿死）。
func mergeSortedPending(a, b []string) []string {
	if len(b) == 0 {
		return a
	}
	out := make([]string, 0, len(a)+len(b))
	i, j := 0, 0
	for i < len(a) && j < len(b) {
		if a[i] <= b[j] {
			out = append(out, a[i])
			i++
			continue
		}
		out = append(out, b[j])
		j++
	}
	out = append(out, a[i:]...)
	return append(out, b[j:]...)
}
