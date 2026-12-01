// Package store 提供任务状态的内存存储。
// 所有方法都可以被多个 goroutine 并发调用。
//
// 已知限制：状态只存在进程内存中，进程重启会丢失全部任务。
package store

import (
	"context"
	"errors"
	"sort"
	"sync"
)

const (
	StatusPending = "pending"
	StatusRunning = "running"
	StatusDone    = "done"
	StatusFailed  = "failed"
	// StatusWaitingApproval 是人类审批中的挂起态（ADR-0027 决策 1）。
	// 它是非终态：任务既没完成也没失败，人工批复后经 ResolveApproval 回到 pending。
	StatusWaitingApproval = "waiting_approval"
)

// ErrNotFound 表示指定 ID 的任务不存在。
// 调用方应当用 errors.Is 判断，而不是比较字符串。
var ErrNotFound = errors.New("task not found")

// ErrNoTaskAvailable 表示当前无处于 pending 状态的任务可供抢占。
var ErrNoTaskAvailable = errors.New("store: no pending task available")

// ErrConflict 表示状态机 CAS 校验失败：任务不在预期的状态，
// 或审批决议的 call_id 与当前挂起的调用不一致。调用方据此回 409。
var ErrConflict = errors.New("store: state conflict")

// ErrMsgServerRestart 是崩溃恢复时为「僵尸 running」写入的终态文案，
// 与优雅停机的 "server shutdown" 区分：它代表上次进程非正常死亡。
const ErrMsgServerRestart = "server restarted unexpectedly"

// TaskStore 是任务存储的抽象接口：内存 Store 与 SQLite SQLStore 都实现它。
// 用接口而非具体类型，是为了让 main 按配置在两种后端间切换
// （ADR-0010：SQLite 持久化可插拔，默认内存）。
type TaskStore interface {
	Create(prompt string) (id string)
	CreateInSession(prompt, sessionID string) (id string)
	Update(id, status string) error
	Get(id string) (Task, error)
	Complete(id, result string, err error) error
	// Delete 移除指定 id 的任务。id 不存在时返回 ErrNotFound，
	// 与 Update/Complete 的语义一致——不存在的 id 不被静默忽略。
	Delete(id string) error
	// RecoverTasks 启动补偿：pending 按提交顺序返回以便重新入队，
	// 僵尸 running（进程非正常死亡的残留）批量标记为 failed。
	// 返回的 recoveredRunning 是被标记失败的任务数。
	RecoverTasks(ctx context.Context) (pendingIDs []string, recoveredRunning int, err error)
	// ClaimNext 原子抢占并返回最老的一个 pending 任务，并将其状态迁移为 running。
	// 若当前无 pending 任务，返回 ErrNoTaskAvailable。
	ClaimNext(ctx context.Context) (Task, error)
	// PendingCount 返回当前处于 pending 状态的任务积压数。
	PendingCount(ctx context.Context) (int64, error)
	// RecordUsage 记录该任务消耗的上游 Token 数（ADR-0021 成本可观测）。
	// 与 Complete 分离：状态机终态裁决与计量是两个关注点，
	// 且失败任务同样计费，不应被终态语义绑架。id 不存在时返回 ErrNotFound。
	RecordUsage(id string, promptTokens, completionTokens int) error
}

// Store 是任务的并发安全容器。
//
// map 本身不支持并发写（会直接 panic），且 Update/Complete 都是
// 读-改-写的复合操作，必须整段加锁才不会丢更新。
type Store struct {
	tasks       map[string]Task
	mu          sync.Mutex
	sessions    map[string]Session
	sessionMsgs map[string][]SessionMessage
	nextMsgID   int64
	// checkpoints 保存步骤级断点（ADR-0027），与 tasks 共用同一把锁：
	// 挂起/批复必须在「任务状态 + 断点」上原子生效，分开加锁会留下半截状态。
	checkpoints map[string]CheckpointRecord
}

// Task 是一个异步任务的全部状态。
//
// 注意：整个结构体会被 api 层序列化后返回给调用方，
// 因此不能往任何字段里放上游返回体、密钥等内部信息。
//
// json tag 必须显式声明：不加 tag 时 encoding/json 会直接用 Go 字段名
// （ID/Status/...，首字母大写），前端按小写字段读就会拿到 undefined。
// 序列化的字段名是对外契约，由 tag 固定，改字段名不会静默破坏调用方。
type Task struct {
	ID        string `json:"id"`
	Status    string `json:"status"` // pending | running | done | failed
	Prompt    string `json:"prompt"`
	Result    string `json:"result"` // 仅 done 时有值
	Error     string `json:"error"`  // 仅 failed 时有值，且必须是脱敏后的粗粒度分类
	SessionID string `json:"session_id,omitempty"`
	// 上游 Token 消耗（ADR-0021）。失败任务也可能非零——失败的调用照样计费。
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
	// PendingApproval 仅在 Status == waiting_approval 时非空（ADR-0027 决策 6）。
	// 结构里只有调用标识、工具名与截断后的参数预览，绝不含上游响应体或密钥。
	PendingApproval *ApprovalSummary `json:"pending_approval,omitempty"`
}

// NewStore 返回一个可用的空 Store。
// 必须用它构造——零值 Store 的 map 为 nil，写入会 panic。
func NewStore() *Store {
	var store Store
	store.tasks = make(map[string]Task)
	store.sessions = make(map[string]Session)
	store.sessionMsgs = make(map[string][]SessionMessage)
	store.checkpoints = make(map[string]CheckpointRecord)
	return &store
}

// CreateInSession 登记一个绑定会话的新任务并返回其 ID，初始状态为 pending。
// ID 为 UUIDv7；生成失败返回空串，调用方据此让本次提交失败。
func (s *Store) CreateInSession(prompt, sessionID string) (id string) {
	id = newTaskID()
	if id == "" {
		return ""
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	s.tasks[id] = Task{
		ID:        id,
		Prompt:    prompt,
		Status:    StatusPending,
		SessionID: sessionID,
	}

	return id
}

// Create 登记一个独立任务（SessionID 为空）并返回其 ID。
func (s *Store) Create(prompt string) (id string) {
	return s.CreateInSession(prompt, "")
}

// Update 只迁移状态，不触碰 Result 和 Error。
// 任务不存在时返回 ErrNotFound——不存在的 ID 不能被静默创建出来。
func (s *Store) Update(id string, status string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	task, ok := s.tasks[id]
	if !ok {
		return ErrNotFound
	}
	// 读-改-写：map 里存的是值，必须整个写回才生效
	task.Status = status
	s.tasks[id] = task

	return nil
}

// Complete 写入任务的终态。err 为 nil 记为 done，否则记为 failed。
//
// 由 Store 自己判断终态，调用方就无法拼出「done 却带着错误」这类
// 自相矛盾的组合——状态与数据的一致性规则只存在这一处。
//
// 返回的 error 描述的是存储操作本身是否成功，与 err 参数无关：
// 任务失败但成功记录下来，返回的仍是 nil。
func (s *Store) Complete(ID string, result string, err error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	task, ok := s.tasks[ID]
	if !ok {
		return ErrNotFound
	}

	if err != nil {
		task.Status = StatusFailed
		task.Error = err.Error()
		task.PendingApproval = nil // 终态不再对外暴露审批上下文
		s.tasks[ID] = task

		return nil
	}

	task.Status = StatusDone
	task.Result = result
	task.PendingApproval = nil

	s.tasks[ID] = task

	return nil
}

// RecordUsage 记录该任务消耗的上游 Token 数；id 不存在返回 ErrNotFound。
// 与 Complete 分离的理由见 TaskStore 接口注释：失败任务同样计费，
// 计量不应被「终态裁决」的语义绑架。
func (s *Store) RecordUsage(id string, promptTokens, completionTokens int) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	task, ok := s.tasks[id]
	if !ok {
		return ErrNotFound
	}
	task.PromptTokens = promptTokens
	task.CompletionTokens = completionTokens
	s.tasks[id] = task
	return nil
}

// Get 返回任务的副本。
// 返回副本而非指针，调用方改动不会污染内部状态，
// 从设计上消除了一整类数据竞争。
func (s *Store) Get(ID string) (Task, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	v, ok := s.tasks[ID]
	if !ok {
		return Task{}, ErrNotFound
	}
	// 审批预览只在挂起态对外可见：状态离开 waiting_approval 后残留的预览
	// 会让调用方误判「还在等人」，也延长了敏感参数在内存中的对外暴露窗口。
	if v.Status != StatusWaitingApproval {
		v.PendingApproval = nil
	}
	return v, nil
}

// Delete 从 map 中移除指定 id 的任务。
// id 不存在时返回 ErrNotFound——与 Update/Complete 一致，不静默成功。
func (s *Store) Delete(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if _, ok := s.tasks[id]; !ok {
		return ErrNotFound
	}
	delete(s.tasks, id)

	return nil
}

// RecoverTasks 在启动阶段修复内存状态：返回 pending 任务（按自增 ID 升序），
// 并把残留的 running（仅可能来自进程重启后未清理）标定为失败。
// 内存实现本身重启即丢失，此方法主要为与 SQLStore 保持同一接口语义。
func (s *Store) RecoverTasks(ctx context.Context) ([]string, int, error) {
	if err := ctx.Err(); err != nil {
		return nil, 0, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	var pending []string
	recovered := 0
	for id, task := range s.tasks {
		switch task.Status {
		case StatusPending:
			pending = append(pending, id)
		case StatusRunning:
			// 有断点的僵尸任务按断点续跑而非整单重跑（ADR-0027 决策 6）；
			// 无断点的维持「进程非正常死亡」的旧语义。
			if s.recoverRunningLocked(ctx, id) {
				pending = append(pending, id)
				continue
			}
			task.Status = StatusFailed
			task.Error = ErrMsgServerRestart
			s.tasks[id] = task
			recovered++
		}
	}

	// UUIDv7 字符串字典序即时间序，直接排字符串即可保持 FIFO。
	sort.Slice(pending, func(i, j int) bool {
		return pending[i] < pending[j]
	})

	return pending, recovered, nil
}

// PendingCount 返回当前处于 pending 状态的任务积压数。
// 用于入队背压检查以及指标度量，加锁遍历防止读写竞争。
func (s *Store) PendingCount(ctx context.Context) (int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	var count int64
	for _, task := range s.tasks {
		if task.Status == StatusPending {
			count++
		}
	}
	return count, nil
}

// ClaimNext 原子抢占并返回最老的一个 pending 任务，并将其状态迁移为 running。
// 遵循 FIFO 调度契约（按自增 ID 排序），若无待处理任务则返回 ErrNoTaskAvailable。
func (s *Store) ClaimNext(ctx context.Context) (Task, error) {
	if err := ctx.Err(); err != nil {
		return Task{}, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	var pending []Task
	for _, task := range s.tasks {
		if task.Status == StatusPending {
			pending = append(pending, task)
		}
	}
	if len(pending) == 0 {
		return Task{}, ErrNoTaskAvailable
	}

	sort.Slice(pending, func(i, j int) bool {
		return pending[i].ID < pending[j].ID
	})

	oldest := pending[0]
	oldest.Status = StatusRunning
	s.tasks[oldest.ID] = oldest

	return oldest, nil
}
