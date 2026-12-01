package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"

	_ "modernc.org/sqlite"
)

// SQLStore 用嵌入式 SQLite 持久化任务，进程重启后任务不丢。
//
// 写操作整体串行（mu）：SQLite 同一时刻只允许一个写者，
// 并发写会直接报 "database is locked"；用 mu 把写串行化后避免该错误。
// 读操作不加 mu，配合 WAL 模式可与写并发，互不阻塞。
type SQLStore struct {
	db   *sql.DB
	mu   sync.Mutex
	path string
}

// NewSQLStore 打开（必要时创建）位于 path 的 SQLite 数据库并建表。
// path 应为非空文件路径；调用方负责保证路径可写。
func NewSQLStore(path string) (*SQLStore, error) {
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, err
	}
	// SQLite 单写者：连接池限 1，确保 busy_timeout 对该库所有连接生效。
	db.SetMaxOpenConns(1)
	// 先设 busy_timeout 再切 WAL：多进程同时首次打开时，journal_mode 变更
	// 也需要等锁；顺序反了会让并发打开直接报 database is locked。
	if _, err := db.Exec("PRAGMA busy_timeout=5000"); err != nil {
		db.Close()
		return nil, err
	}
	// WAL：读不阻塞写、崩溃恢复更稳；busy_timeout 让写冲突时短等而非立刻报错。
	if _, err := db.Exec("PRAGMA journal_mode=WAL"); err != nil {
		db.Close()
		return nil, err
	}
	if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS tasks (
		id         TEXT PRIMARY KEY,
		status     TEXT NOT NULL,
		prompt     TEXT NOT NULL,
		result     TEXT NOT NULL DEFAULT '',
		error      TEXT NOT NULL DEFAULT '',
		session_id TEXT NOT NULL DEFAULT '',
		prompt_tokens     INTEGER NOT NULL DEFAULT 0,
		completion_tokens INTEGER NOT NULL DEFAULT 0
	)`); err != nil {
		db.Close()
		return nil, err
	}
	// 兼容已有数据库迁移：老库缺列时补列（ADR-0021 的 token 计量列同此路径）。
	if err := ensureTaskColumn(db, "ALTER TABLE tasks ADD COLUMN session_id TEXT NOT NULL DEFAULT ''", "session_id"); err != nil {
		db.Close()
		return nil, err
	}
	if err := ensureTaskColumn(db, "ALTER TABLE tasks ADD COLUMN prompt_tokens INTEGER NOT NULL DEFAULT 0", "prompt_tokens"); err != nil {
		db.Close()
		return nil, err
	}
	if err := ensureTaskColumn(db, "ALTER TABLE tasks ADD COLUMN completion_tokens INTEGER NOT NULL DEFAULT 0", "completion_tokens"); err != nil {
		db.Close()
		return nil, err
	}
	// 旧库（P9/P10 时代）的 id 是 INTEGER AUTOINCREMENT；UUIDv7 需要 TEXT 主键。
	// 先确保列齐全再重建表，避免迁移时 SELECT 到不存在的列。
	if err := migrateTasksIDToText(db); err != nil {
		db.Close()
		return nil, err
	}
	// idx_tasks_status 必须在迁移之后建：重建 tasks 表会连带删掉旧索引。
	// 它支撑 ClaimNext 的「最老 pending 一条」与 PendingCount 的聚合计数；
	// 复合列顺序 (status, id) 同时服务 WHERE status=? 与 ORDER BY id ASC。
	if _, err := db.Exec("CREATE INDEX IF NOT EXISTS idx_tasks_status ON tasks(status, id)"); err != nil {
		db.Close()
		return nil, fmt.Errorf("sqlstore: create idx_tasks_status: %w", err)
	}
	if err := initSessionSchema(db); err != nil {
		db.Close()
		return nil, err
	}
	// 步骤级断点表（ADR-0027）：与会话表同批初始化，确保任何版本组合都能开机自愈。
	if err := initCheckpointSchema(db); err != nil {
		db.Close()
		return nil, err
	}
	return &SQLStore{db: db, path: path}, nil
}

// ensureTaskColumn 幂等补列：老库升级时列已存在会被 SQLite 报 duplicate column name，
// 那是预期状态而非错误；其余错误一律上抛（不静默吞掉迁移失败）。
func ensureTaskColumn(db *sql.DB, ddl, column string) error {
	if _, err := db.Exec(ddl); err != nil && !strings.Contains(err.Error(), "duplicate column name") {
		return fmt.Errorf("sqlstore: migrate tasks.%s: %w", column, err)
	}
	return nil
}

// migrateTasksIDToText 把旧版 `id INTEGER PRIMARY KEY AUTOINCREMENT` 的 tasks
// 表重建为 TEXT 主键，并把旧数值 ID 原样转成字符串（旧记录仍可按 "1" 查询）。
// 已是 TEXT 主键时直接返回。迁移与列补齐分开：调用点保证列已齐全。
func migrateTasksIDToText(db *sql.DB) error {
	var ddl string
	err := db.QueryRow("SELECT sql FROM sqlite_master WHERE type='table' AND name='tasks'").Scan(&ddl)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("sqlstore: inspect tasks schema: %w", err)
	}
	normalized := strings.Join(strings.Fields(ddl), " ")
	if !strings.Contains(normalized, "id INTEGER PRIMARY KEY") {
		return nil
	}

	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback() // 已 Commit 后返回 ErrTxDone，可安全忽略

	stmts := []string{
		`CREATE TABLE tasks_uuid (
			id         TEXT PRIMARY KEY,
			status     TEXT NOT NULL,
			prompt     TEXT NOT NULL,
			result     TEXT NOT NULL DEFAULT '',
			error      TEXT NOT NULL DEFAULT '',
			session_id TEXT NOT NULL DEFAULT '',
			prompt_tokens     INTEGER NOT NULL DEFAULT 0,
			completion_tokens INTEGER NOT NULL DEFAULT 0
		)`,
		`INSERT INTO tasks_uuid (id, status, prompt, result, error, session_id, prompt_tokens, completion_tokens)
		 SELECT CAST(id AS TEXT), status, prompt, result, error, session_id, prompt_tokens, completion_tokens FROM tasks`,
		`DROP TABLE tasks`,
		`ALTER TABLE tasks_uuid RENAME TO tasks`,
	}
	for _, stmt := range stmts {
		if _, err := tx.Exec(stmt); err != nil {
			return fmt.Errorf("sqlstore: migrate tasks.id to TEXT: %w", err)
		}
	}
	return tx.Commit()
}

// Close 释放底层数据库连接。进程停机时调用。
func (s *SQLStore) Close() error {
	return s.db.Close()
}

// CreateInSession 写入带会话关联的 pending 任务并返回 UUIDv7 id。
// 极端情况下写入失败返回空串，调用方会据此让该次提交失败而非静默丢失。
func (s *SQLStore) CreateInSession(prompt, sessionID string) string {
	id := newTaskID()
	if id == "" {
		return ""
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if _, err := s.db.Exec(
		"INSERT INTO tasks (id, status, prompt, session_id) VALUES (?, ?, ?, ?)",
		id, StatusPending, prompt, sessionID,
	); err != nil {
		slog.Error("sqlstore: create in session", "error", err)
		return ""
	}
	return id
}

// Create 写入独立 pending 任务并返回 id。
func (s *SQLStore) Create(prompt string) string {
	return s.CreateInSession(prompt, "")
}

// Get 按 id 读取任务；不存在返回 ErrNotFound（与内存实现语义一致）。
// 读不加 mu，允许与写并发。
func (s *SQLStore) Get(id string) (Task, error) {
	var t Task
	err := s.db.QueryRow(
		"SELECT id, status, prompt, result, error, session_id, prompt_tokens, completion_tokens FROM tasks WHERE id = ?", id,
	).Scan(&t.ID, &t.Status, &t.Prompt, &t.Result, &t.Error, &t.SessionID, &t.PromptTokens, &t.CompletionTokens)
	if errors.Is(err, sql.ErrNoRows) {
		return Task{}, ErrNotFound
	}
	if err != nil {
		return Task{}, err
	}
	if t.Status == StatusWaitingApproval {
		s.attachPendingApproval(&t)
	}
	return t, nil
}

// Update 只迁移状态；id 不存在返回 ErrNotFound。
func (s *SQLStore) Update(id, status string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	res, err := s.db.Exec("UPDATE tasks SET status = ? WHERE id = ? AND status IN ('pending','running')", status, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// Complete 写入终态：err 为空记 done，否则记 failed。
// 终态规则与内存实现一致，由本方法统一裁决，杜绝"done 却带 error"。
func (s *SQLStore) Complete(ID, result string, err error) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	status := StatusDone
	var e string
	if err != nil {
		status = StatusFailed
		e = err.Error()
	}

	// 终态只能从 pending/running 写入：已经 done/failed 的任务不能被另一个
	// 实例（或重复调用）覆盖，避免 failed 被旧 worker 翻回 done。
	res, execErr := s.db.Exec(
		"UPDATE tasks SET status = ?, result = ?, error = ? WHERE id = ? AND status IN ('pending','running')",
		status, result, e, ID,
	)
	if execErr != nil {
		return execErr
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// Delete 按 id 删除任务；id 不存在返回 ErrNotFound（与内存实现语义一致）。
// 依赖 RowsAffected 判断是否命中，因为 DELETE 不命中是「成功删了 0 行」而非错误。
func (s *SQLStore) Delete(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	res, err := s.db.Exec("DELETE FROM tasks WHERE id = ?", id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// RecoverTasks 实现掉电/被 Kill 后的启动补偿：
//   - 所有 pending 按 id 升序返回，由 main 重新灌入 worker 队列；
//   - 所有 running 是上次进程非正常死亡的「幽灵任务」：有可续跑断点的回 pending
//     从断点续跑（ADR-0027），无断点的标定为 failed，避免客户端永久轮询一个不变的状态。
//
// 两步在同一事务内完成：要么全部补偿成功，要么全部回滚。
func (s *SQLStore) RecoverTasks(ctx context.Context) ([]string, int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, 0, err
	}
	defer tx.Rollback() // 已 Commit 后 Rollback 返回 ErrTxDone，可安全忽略

	rows, err := tx.QueryContext(ctx, "SELECT id FROM tasks WHERE status = ? ORDER BY id ASC", StatusPending)
	if err != nil {
		return nil, 0, err
	}
	var pending []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, 0, err
		}
		pending = append(pending, id)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, 0, err
	}
	rows.Close()

	// 有断点的僵尸任务回到 pending 续跑，其余标 failed（ADR-0027 决策 6）。
	resumed, failed, err := recoverRunningTasks(ctx, tx)
	if err != nil {
		return nil, 0, err
	}
	pending = mergeSortedPending(pending, resumed)

	if err := tx.Commit(); err != nil {
		return nil, 0, err
	}
	return pending, failed, nil
}

// RecordUsage 记录该任务消耗的上游 Token 数；id 不存在返回 ErrNotFound。
// 写操作走 mu 串行化（SQLite 单写者），与 Complete 同一纪律。
func (s *SQLStore) RecordUsage(id string, promptTokens, completionTokens int) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	res, err := s.db.Exec(
		"UPDATE tasks SET prompt_tokens = ?, completion_tokens = ? WHERE id = ?",
		promptTokens, completionTokens, id,
	)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// PendingCount 返回处于 pending 状态的任务积压数。
// 纯只读统计，WAL 模式下并发安全且不阻塞写操作。
func (s *SQLStore) PendingCount(ctx context.Context) (int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	var count int64
	err := s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM tasks WHERE status = ?", StatusPending).Scan(&count)
	if err != nil {
		return 0, err
	}
	return count, nil
}

// ClaimNext 原子抢占并返回最老的一个 pending 任务，并将其状态迁移为 running。
// 利用互斥锁串行化写操作，结合 CAS（WHERE id = ? AND status = 'pending'）保证
// 高并发争抢下同一任务绝不被重复消费。无待处理任务时返回 ErrNoTaskAvailable。
func (s *SQLStore) ClaimNext(ctx context.Context) (Task, error) {
	if err := ctx.Err(); err != nil {
		return Task{}, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	var t Task
	err := s.db.QueryRowContext(ctx,
		"SELECT id, prompt, result, error, session_id, prompt_tokens, completion_tokens FROM tasks WHERE status = ? ORDER BY id ASC LIMIT 1",
		StatusPending,
	).Scan(&t.ID, &t.Prompt, &t.Result, &t.Error, &t.SessionID, &t.PromptTokens, &t.CompletionTokens)
	if errors.Is(err, sql.ErrNoRows) {
		return Task{}, ErrNoTaskAvailable
	}
	if err != nil {
		return Task{}, err
	}

	res, err := s.db.ExecContext(ctx,
		"UPDATE tasks SET status = ? WHERE id = ? AND status = ?",
		StatusRunning, t.ID, StatusPending,
	)
	if err != nil {
		return Task{}, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return Task{}, err
	}
	if n == 0 {
		return Task{}, ErrNoTaskAvailable
	}

	t.Status = StatusRunning
	return t, nil
}
