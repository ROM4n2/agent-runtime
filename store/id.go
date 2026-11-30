package store

import (
	"log/slog"

	"github.com/google/uuid"
)

// newTaskID 生成 UUIDv7 任务 ID。
//
// 选 v7 而不是 v4：前 48 位是毫秒时间戳，字符串字典序即创建时间序，
// ClaimNext 的 ORDER BY id ASC 不需要额外排序列；同时不再暴露可枚举的
// 自增 ID（顺序 ID 是典型的 IDOR 面）。
func newTaskID() string {
	id, err := uuid.NewV7()
	if err != nil {
		// crypto/rand 失败属于进程级异常；返回空串由调用方转为提交失败，
		// 不静默生成可碰撞的降级 ID。
		slog.Error("store: generate uuidv7 task id", "error", err)
		return ""
	}
	return id.String()
}
