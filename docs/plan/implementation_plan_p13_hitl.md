# Implementation Plan: P13 Step-Level Checkpoint & Human-in-the-Loop (HITL) Approval

**Branch**: `feat/p13-checkpoint-hitl` (isolated from `master`)  
**ADR Reference**: `docs/adr/0027-checkpoint-and-hitl-approval.md`  
**Repo Invariants Anchor**: `AGENTS.md` (all Go commands with `GOWORK=off`, strict line budget `<= 400` prod / `<= 800` test lines, root AST DAG whitelist, zero new third-party dependencies, Chinese comments explaining "why")

---

## 一键交给本地 Agent 的总控提示词（直接复制使用）

> 请先将 `0027-checkpoint-and-hitl-approval.md` 放到 `docs/adr/`，将本文件放到 `docs/implementation_plan_p13_hitl.md`，然后把下面整段提示词发给本地 Coding Agent（如 Claude Code / Codex / Hermes）：

```text
请严格阅读 ./AGENTS.md、./architecture_test.go、./docs/adr/0027-checkpoint-and-hitl-approval.md 与 ./docs/implementation_plan_p13_hitl.md，按计划分步完成 P13（步骤级 Checkpoint 与 Human-in-the-Loop 工具审批流）的实现与测试。

硬性红线（每完成一个 Task 必须自检）：
1. 所有 go 命令必须带 `GOWORK=off`；不得引入任何新的第三方依赖。
2. 严守 `architecture_test.go`：
   - 严禁修改 `allowedInternalImports`（尤其是 `store` 必须保持零内部依赖，`agent` 严禁 import `store`，`api` 严禁 import `worker`）。
   - 所有生产 `.go` 文件严格 <= 400 行、测试文件 <= 800 行。注意 `worker/pool.go` 当前已 399 行、`store/sql.go` 当前已 380 行，必须通过新建同包文件（`store/checkpoint.go`、`store/sql_checkpoint.go`、`agent/checkpoint.go`、`worker/checkpoint.go`、`api/approval_handler.go`）拆分职责，禁止把这两个文件撑爆。
3. 严守任务终态不变量：终态（done/failed）只能经 `store.Complete` 写入；`waiting_approval` 是非终态；对外 `Task` 结构体绝不泄漏上游响应体或密钥。
4. 按 Gate 0 -> Task 1 -> Task 2 -> Task 3 -> Task 4 -> Task 5 -> Task 6 顺序 TDD 推进，每个 Task 完成后运行对应单测 + `GOWORK=off go test . -run 'TestArchitecture_' -count=1`，并按 Conventional Commits 提交独立 commit（不要 push）。
5. 全部完成后执行完整验证基线：
   - `GOWORK=off go build ./...`
   - `GOWORK=off go vet ./...`
   - `GOWORK=off go test -race ./... -count=1`
   - `GOWORK=off go test . -run 'TestArchitecture_' -count=1`
   - `python3 scripts/check_repo_hygiene.py --all`
   - `python3 scripts/check_repo_structure.py --all`
```

---

## [NOTE] Architectural Anti-Bloat Strategy (文件防膨胀与模块解耦战略)

1. **绝对行数预算防护（Line Budget Guard）**：
   - `worker/pool.go` 当前 **399 行**（仅剩 1 行余量）：严禁直接往 `pool.go` 堆代码；所有断点加载、每步落盘、审批挂起处理全部放入新建的 `worker/checkpoint.go`，必要时将 `pool.go` 中已有的一段独立辅助函数同步迁出以留出安全余量。
   - `store/sql.go` 当前 **380 行**：新建 `store/sql_checkpoint.go` 承载 `task_checkpoints` DDL、迁移与 CRUD，`sql.go` 中仅增加 1 行 schema 初始化调用。
   - `agent/engine.go` 当前 **233 行**：将 `Checkpoint`、`ApprovalDecision`、`ApprovalRequiredError` 与待执行队列消费辅助逻辑放进 `agent/checkpoint.go`，`engine.go` 保持 ≤ 300 行。
   - `api/handler.go` 当前 **257 行**：新建 `api/approval_handler.go` 实现 `POST /tasks/{id}/approve`，`handler.go` 仅注册路由。
2. **AST DAG 依赖单向守恒（AST DAG Invariant）**：
   - `store` 依赖 `{}`：`CheckpointRecord` 中保存透明 `PayloadJSON string`，不解析 `llm.Message`。
   - `agent` 依赖 `{"agent-runtime/agent/tool", "agent-runtime/llm"}`：通过 `RunOptions` 回调与错误类型向上汇报，不接触 `store`。
   - `worker` 负责 `agent.Checkpoint` ⇄ `store.CheckpointRecord` 的 JSON 编解码与状态协调。
   - `api` 仅依赖 `store`（类型断言 `store.CheckpointStore`）和 `TaskRunner.Enqueue(id)`，不 import `worker`。

---

## [NOTE] Active Frontier (Unblocked Tasks)

### Gate 0: Branch Isolation & Baseline Check [Tier: 1-Light]

**Files:**
- Place: `docs/adr/0027-checkpoint-and-hitl-approval.md`
- Place: `docs/implementation_plan_p13_hitl.md`

**Step Breakdown:**
- [ ] Step 1: Run `GOWORK=off go test -race ./... -count=1` on `master` to confirm 100% green baseline.
- [ ] Step 2: Checkout branch `feat/p13-checkpoint-hitl`.
- [ ] Step 3: Commit ADR-0027 and this plan with `docs(adr): add ADR-0027 and P13 plan for checkpoint and HITL approval`.

---

### Task 1: Store Layer — `waiting_approval` 状态与 `CheckpointStore`（内存 + SQLite）[Tier: 2-Standard]

**Files:**
- Modify: `store/store.go` (add `StatusWaitingApproval`, `ErrConflict`, `ApprovalSummary`, and `PendingApproval *ApprovalSummary` field on `Task`)
- Create: `store/checkpoint.go` (`CheckpointRecord`, `CheckpointStore` interface, memory implementation on `*Store`)
- Create: `store/sql_checkpoint.go` (`task_checkpoints` table DDL, SQLite implementation on `*SQLStore`, and checkpoint-aware `RecoverTasks` helper)
- Modify: `store/sql.go` (call `initCheckpointSchema` in `NewSQLStore` and check checkpoint in `RecoverTasks`; keep `sql.go <= 395` lines)
- Create: `store/checkpoint_test.go` (memory + SQLite unit tests, including concurrent CAS approval conflict & reopen persistence)

**Interfaces:**
```go
// store/store.go
const StatusWaitingApproval = "waiting_approval"

var ErrConflict = errors.New("store: state conflict")

type ApprovalSummary struct {
    CallID           string `json:"call_id"`
    Tool             string `json:"tool"`
    ArgumentsPreview string `json:"arguments_preview,omitempty"`
}

// Task 新增字段：
// PendingApproval *ApprovalSummary `json:"pending_approval,omitempty"`

// store/checkpoint.go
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

type CheckpointStore interface {
    SaveCheckpoint(ctx context.Context, rec CheckpointRecord) error
    LoadCheckpoint(ctx context.Context, taskID string) (CheckpointRecord, bool, error)
    DeleteCheckpoint(ctx context.Context, taskID string) error
    // SuspendForApproval 在单事务内保存断点并将任务从 running 迁移为 waiting_approval。
    SuspendForApproval(ctx context.Context, rec CheckpointRecord) error
    // ResolveApproval 在单事务内 CAS 校验 waiting_approval 与 callID，写入 decisionJSON 并切回 pending。
    // 状态不匹配或 callID 不一致返回 ErrConflict；任务不存在返回 ErrNotFound。
    ResolveApproval(ctx context.Context, taskID, callID, decisionJSON string) error
}
```

**Subagent Prompt Scaffold:**
> "Implement Task 1 in `store` package:
> 1. Add `StatusWaitingApproval`, `ErrConflict`, `ApprovalSummary`, and `PendingApproval *ApprovalSummary` to `store/store.go`.
> 2. Create `store/checkpoint.go` with `CheckpointRecord`, `CheckpointStore` interface, and mutex-protected memory implementation on `*Store`. Ensure `Get(id)` populates `PendingApproval` only when `Status == StatusWaitingApproval` and clears it on resume/complete.
> 3. Create `store/sql_checkpoint.go` with `task_checkpoints` DDL and transactional `SuspendForApproval` / `ResolveApproval` on `*SQLStore`. Update `RecoverTasks` so zombie `running` tasks with a saved non-approval checkpoint (`pending_call_id == ""`) are reset to `pending` (returned in `pendingIDs`) rather than failed.
> 4. Keep `store/store.go`, `store/sql.go`, `store/checkpoint.go`, `store/sql_checkpoint.go` all <= 400 lines and zero internal imports.
> 5. Write thorough tests in `store/checkpoint_test.go` covering CAS conflict (10 goroutines racing `ResolveApproval`), DB reopen persistence, and crash recovery from checkpoint.
> 6. Run `GOWORK=off go test -race ./store/... -count=1` and `GOWORK=off go test . -run 'TestArchitecture_' -count=1`."

**Commit**: `feat(store): add CheckpointStore and waiting_approval state machine`

---

### Task 2: Agent Kernel — 工具审批契约、断点快照与局部恢复 [Tier: 2-Standard]

**Files:**
- Modify: `agent/tool/tool.go` (add optional `ApprovalClassifier` interface: `RequiresApproval() bool`)
- Create: `agent/checkpoint.go` (`Checkpoint`, `ApprovalDecision`, `ApprovalRequiredError`, `ErrApprovalRejected`, helper `requiresApproval`, helper to resume `PendingCalls`)
- Modify: `agent/engine.go` (extend `RunOptions` with `InitialCheckpoint`, `Decision`, `OnCheckpoint`, `ApprovalTools`; emit `KindApprovalRequired` trace step; invoke `OnCheckpoint` after each completed step)
- Modify: `agent/trace.go` (add `KindApprovalRequired = "approval_required"`)
- Create: `agent/checkpoint_test.go` (unit tests for partial multi-tool resume without re-running completed tool, approve flow, reject-as-message vs reject-abort flow, allowlist precedence over approval)

**Interfaces:**
```go
// agent/tool/tool.go
type ApprovalClassifier interface {
    RequiresApproval() bool
}

// agent/checkpoint.go
var ErrApprovalRejected = errors.New("agent: tool call rejected by user")

type Checkpoint struct {
    Step         int            `json:"step"`
    Turns        []llm.Message  `json:"turns"`
    TotalTokens  int            `json:"total_tokens"`
    ToolCalls    int            `json:"tool_calls"`
    PendingCalls []llm.ToolCall `json:"pending_calls,omitempty"`
}

type ApprovalDecision struct {
    CallID        string `json:"call_id"`
    Approved      bool   `json:"approved"`
    Reason        string `json:"reason,omitempty"`
    AbortOnReject bool   `json:"abort_on_reject,omitempty"`
}

type ApprovalRequiredError struct {
    CallID     string
    ToolName   string
    Arguments  string
    Checkpoint Checkpoint
}
```

**Subagent Prompt Scaffold:**
> "Implement Task 2 in `agent/tool` and `agent`:
> 1. Add `ApprovalClassifier` to `agent/tool/tool.go`.
> 2. Create `agent/checkpoint.go` with `Checkpoint`, `ApprovalDecision`, `ApprovalRequiredError`, `ErrApprovalRejected`, and helper methods so `agent/engine.go` stays <= 300 lines.
> 3. In `agent/engine.go`:
>    - When `opts.InitialCheckpoint != nil`, restore `step`, `turns`, `totalTokens`, `toolCalls`.
>    - If `PendingCalls` is non-empty, consume `PendingCalls[0]` using `opts.Decision` (execute if approved; if rejected and `AbortOnReject`, return `ErrApprovalRejected`; if rejected and `!AbortOnReject`, append `"error: tool call rejected by user: <reason>"` as tool result), then execute remaining `PendingCalls[1:]` (checking approval for each as well!), then `step++` and call `OnCheckpoint`.
>    - During normal tool loops, check `tool_allowlist` FIRST (ADR-0022), then check `requiresApproval` (tool implements `ApprovalClassifier` OR `opts.ApprovalTools[name]`). If required, emit `KindApprovalRequired` and return `&ApprovalRequiredError{...}` with `PendingCalls: resp.ToolCalls[i:]`.
>    - After each completed tool-execution round (all tools in that step finished), call `opts.OnCheckpoint` with `PendingCalls: nil` and `Step: step + 1`.
> 4. Write `agent/checkpoint_test.go` verifying that in a `[calculate, risky_tool]` turn, `calculate` executes EXACTLY ONCE across suspend + resume.
> 5. Run `GOWORK=off go test -race ./agent/... -count=1` and `GOWORK=off go test . -run 'TestArchitecture_' -count=1`."

**Commit**: `feat(agent): support step checkpoints and HITL approval pause/resume`

---

### Task 3: Config, Metrics & Worker Integration（含 400 行防膨胀）[Tier: 2-Standard]

**Files:**
- Modify: `config/config.go` & `config.yaml.example` (add `approval_required_tools` / `APPROVAL_REQUIRED_TOOLS`)
- Modify: `metrics/metrics.go` (add `agent_approval_requests_total` and `agent_approval_decisions_total` counters; keep existing metric invariants intact)
- Create: `worker/checkpoint.go` (JSON marshal/unmarshal between `agent.Checkpoint` and `store.CheckpointRecord`, `truncatePreview(args, 512)`, `loadResumeState`, `handleApprovalSuspend`, `saveStepCheckpoint`)
- Modify: `worker/pool.go` (wire `ApprovalTools` config + 1-line hook calls to `worker/checkpoint.go`; **MUST keep `worker/pool.go <= 400` lines** — if needed, move small helper from `pool.go` to `worker/checkpoint.go`)
- Modify: `worker/terminal.go` (map `agent.ErrApprovalRejected` → `errors.New("approval rejected")`)
- Create: `worker/checkpoint_test.go` (verify worker slot is released on `waiting_approval` with `worker_concurrency=1`, running gauge returns to 0 while suspended, and task completes after `ResolveApproval` + `Enqueue`)

**Subagent Prompt Scaffold:**
> "Implement Task 3 in `config`, `metrics`, and `worker`:
> 1. Add `ApprovalRequiredTools` (`approval_required_tools` / `APPROVAL_REQUIRED_TOOLS`) to `config/config.go` and `config.yaml.example` (plus `config` unit test).
> 2. Add `IncApprovalRequested()` and `IncApprovalDecision(decision string)` in `metrics/metrics.go`.
> 3. Create `worker/checkpoint.go` to bridge `worker.Pool` with optional `store.CheckpointStore`:
>    - Before running agent, load checkpoint (if any) and decode `PayloadJSON` + `DecisionJSON` into `agent.RunOptions`.
>    - Pass `OnCheckpoint` callback that persists step checkpoint (ignoring errors only with warn log, or failing cleanly).
>    - When `agent.RunWithOptions` returns `*agent.ApprovalRequiredError`: call `SuspendForApproval` (with `ArgumentsPreview` truncated to 512 bytes), DO NOT call `store.Complete`, DO NOT append final session turn, ensure `agent_tasks_running` decrements on return, and emit SSE/trace notification.
>    - On terminal `store.Complete`, delete stale checkpoint via `DeleteCheckpoint`.
> 4. Keep `worker/pool.go` strictly <= 400 lines!
> 5. Write `worker/checkpoint_test.go` proving that with `worker_concurrency=1`, suspending Task A lets Task B run and complete immediately while A waits for approval.
> 6. Run `GOWORK=off go test -race ./config/... ./metrics/... ./worker/... -count=1` and `GOWORK=off go test . -run 'TestArchitecture_' -count=1`."

**Commit**: `feat(worker): wire step checkpointing and HITL suspension into worker pool`

---

### Task 4: API Endpoint & SSE Event (`POST /tasks/{id}/approve`)[Tier: 2-Standard]

**Files:**
- Create: `api/approval_handler.go` (`handleApprove`: parse JSON, validate `call_id`, call `CheckpointStore.ResolveApproval`, call `runner.Enqueue(id)`, return `202` or `409`/`404`/`400`)
- Modify: `api/handler.go` (register `POST /tasks/{id}/approve` under full middleware chain `wrap(...)`)
- Modify: `api/events.go` (forward `KindApprovalRequired` as SSE `event: approval_required` and close stream cleanly or notify client)
- Modify: `main.go` (pass `conf.ApprovalRequiredTools` into `worker.Pool` before `Start()`)
- Create: `api/approval_handler_test.go` (end-to-end `httptest` test: `POST /run` → `GET /tasks/{id}` sees `waiting_approval` + `pending_approval` → concurrent `POST /approve` 1×202 + N×409 → `GET /tasks/{id}` sees `done`)

**API Contract:**
- `POST /tasks/{id}/approve`
  - Request: `{"call_id": "call_1", "approved": true, "reason": "ok", "abort_on_reject": false}`
  - Response:
    - `202 Accepted`: `{"id": "<task_id>", "status": "pending"}`
    - `400 Bad Request`: missing `call_id` or invalid JSON
    - `404 Not Found`: task does not exist
    - `409 Conflict`: task is not in `waiting_approval` or `call_id` does not match

**Subagent Prompt Scaffold:**
> "Implement Task 4 in `api` and `main.go`:
> 1. Create `api/approval_handler.go` implementing `POST /tasks/{id}/approve`. Type-assert `h.store` to `store.CheckpointStore` (if unsupported, return 501). Call `ResolveApproval` and then `h.runner.Enqueue(id)`. Map `store.ErrNotFound` -> 404, `store.ErrConflict` -> 409.
> 2. Register `POST /tasks/{id}/approve` with `wrap(...)` in `api/handler.go`.
> 3. Ensure `api/events.go` handles `agent.KindApprovalRequired` as SSE `event: approval_required` and stops waiting when task transitions to `waiting_approval` (so SSE clients don't hang waiting for `done`).
> 4. Wire `conf.ApprovalRequiredTools` in `main.go`.
> 5. Write end-to-end `httptest` tests in `api/approval_handler_test.go` covering approve, reject-continue, reject-abort, and 10-way concurrent approve race.
> 6. Run `GOWORK=off go test -race ./api/... . -count=1`."

**Commit**: `feat(api): add POST /tasks/{id}/approve endpoint and SSE approval_required event`

---

### Task 5: End-to-End Verification, Docs Sync & Hygiene Gates [Tier: 1-Light]

**Files:**
- Update: `README.md` (add `POST /tasks/{id}/approve` to API table, `approval_required_tools` to config section, and `waiting_approval` to status flow)
- Update: `ARCHITECTURE.md` (mention ADR-0027 checkpoint & HITL state machine)
- Update: `CHANGELOG.md` (add under `[Unreleased] -> Added`)

**Final Verification Commands (ALL MUST PASS):**
```bash
GOWORK=off go build ./...
GOWORK=off go vet ./...
GOWORK=off go test -race ./... -count=1
GOWORK=off go test . -run 'TestArchitecture_' -count=1
python3 scripts/check_repo_hygiene.py --all
python3 scripts/check_repo_structure.py --all
```

**Commit**: `docs: document P13 checkpointing and HITL approval flow`
