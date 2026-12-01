package store

// 本文件提供「当前挂起等人工审批的任务数」这一只读统计（ADR-0027）。
//
// 它是 /metrics 上 agent_tasks_waiting_approval 的唯一数据源：指标在 scrape
// 时刻回调本方法实时取数，而不是由挂起/批复两处各自维护一份镜像计数——
// 镜像计数一旦漏掉某条路径（如批复 CAS 失败、进程重启），就会长期与状态机
// 漂移，而排障者恰恰靠这个数据判断审批流是否堵塞。

import "context"

// ApprovalCounter 暴露挂起审批任务的统计能力。
//
// 与 CheckpointStore / SessionStore 同一手法：独立接口 + 类型断言装配，
// 不把 TaskStore 扩张成胖接口——只实现 TaskStore 的测试桩不该为一个与它
// 无关的审批统计补方法。
type ApprovalCounter interface {
	// WaitingApprovalCount 返回当前处于 waiting_approval 的任务数。
	WaitingApprovalCount(ctx context.Context) (int64, error)
}

// WaitingApprovalCount 返回内存后端中处于 waiting_approval 的任务数。
// 整段持锁遍历，与 PendingCount 同一纪律：只在锁内读状态，绝不裸读 map。
func (s *Store) WaitingApprovalCount(ctx context.Context) (int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	var count int64
	for _, task := range s.tasks {
		if task.Status == StatusWaitingApproval {
			count++
		}
	}
	return count, nil
}

// WaitingApprovalCount 返回 SQLite 后端中处于 waiting_approval 的任务数。
// 与 PendingCount 一样是纯只读聚合，走 tasks(status, id) 复合索引，
// WAL 下不阻塞写操作。
func (s *SQLStore) WaitingApprovalCount(ctx context.Context) (int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	var count int64
	err := s.db.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM tasks WHERE status = ?", StatusWaitingApproval).Scan(&count)
	if err != nil {
		return 0, err
	}
	return count, nil
}
