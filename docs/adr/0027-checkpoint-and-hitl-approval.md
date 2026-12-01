# ADR-0027：步骤级 Checkpoint 与 Human-in-the-Loop（HITL）工具审批流

- **日期**：2026-12-01
- **状态**：提议中（P13 里程碑）
- **上游依赖**：ADR-0008（Agent 工具循环）、ADR-0010（SQLite 持久化）、ADR-0013（分层与依赖倒置）、ADR-0015（崩溃恢复）、ADR-0019（事务性任务队列）、ADR-0022（运行时治理）
- **下游影响**：`agent/tool/tool.go`、`agent/checkpoint.go`、`agent/engine.go`、`store/store.go`、`store/checkpoint.go`、`store/sql_checkpoint.go`、`worker/checkpoint.go`、`worker/pool.go`、`api/approval_handler.go`、`api/handler.go`、`config/config.go`、`metrics/metrics.go`
- **上位规范**：`AGENTS.md`（零新增第三方依赖、单向 DAG 白名单、生产文件 ≤400 行、测试文件 ≤800 行、`exit 0` 不是正确性证据）

---

## 背景与痛点

P1–P12 之后，`agent-runtime` 已具备事务性队列、崩溃重灌、混合检索、OTel 追踪与 MCP 接入，但面向企业生产级长任务与有副作用工具时，仍存在三处硬伤：

1. **崩溃恢复颗粒度过粗**：当前 `RecoverTasks` 遇到进程异常重启时，只能将僵尸 `running` 任务标记为 `failed`（`server restarted unexpectedly`）或整单重跑。若任务在 5 步 ReAct 循环的第 4 步崩溃，前 3 步的 LLM 费用与工具副作用会被重复触发。
2. **高危工具缺少人工兜底（HITL）**：当前运行期治理（ADR-0022）只有非黑即白的 `tool_allowlist`——要么完全放行，要么直接拒绝终止。企业真实场景中，写库、发工单、调用外部写接口等操作需要**暂停执行、交由人工确认、批准后原地续跑**。
3. **长等待不能占死 Worker 槽位**：若在工具 `Execute` 内部阻塞等待人工审批，会长期占死 `worker_concurrency`（默认 3）里的 goroutine；只需 3 个待审批任务就能把整个运行时打满。

因此，本 ADR 把**步骤级 Checkpoint（持久化断点）**与**异步状态机审批流（`waiting_approval`）**作为同一组底座能力落地：命中高危工具时落盘断点并释放 Worker，人工审批通过后通过原有事务队列重新调度并从断点恢复。

---

## 决策

### 决策 1：扩展任务状态机，新增非终态 `waiting_approval`

在 `store` 包新增状态常量：

```go
const StatusWaitingApproval = "waiting_approval"
```

状态迁移路径：

- `pending → running`：`ClaimNext` 原子抢占（不变）
- `running → waiting_approval`：`SuspendForApproval` 单事务落盘断点并挂起，随后 Worker 释放 `agent_tasks_running` 计数与 goroutine
- `waiting_approval → pending`：`ResolveApproval` 单事务 CAS 校验 `status='waiting_approval'` 且 `pending_call_id` 匹配，写入审批决定并切回 `pending`，由 `api` 调用 `runner.Enqueue(id)` 唤醒 Worker Pool
- `running → done / failed`：仍严格保持「任务终态只能由 `store.Complete` 写」的不变量（`AGENTS.md`）

**取消语义边界（补充决策）**：`POST /tasks/{id}/cancel` 仅作用于 in-flight（`running`）任务——
它经 `Pool.Cancel` 命中 context 因果链物理中断上游调用，而 `waiting_approval` 的任务没有在飞句柄，
该端点必须返回 `409 Conflict` 而不是「取消成功」。放弃挂起任务统一走 `POST /tasks/{id}/approve`
且 `approved=false, abort_on_reject=true`：`ResolveApproval` 用 CAS 把「消费决议 + 状态迁移」放进
同一个事务，拒绝理由经 `Errors-As-Messages` 喂回模型或直接落粗粒度终态。
两条语义都通往同一状态机入口，避免「取消」与「拒绝」各自写终态、各自清理断点，
留下悬空断点让崩溃恢复把已放弃的任务翻回可执行态。

### 决策 2：工具风险声明采用可选契约 + 配置兜底双轨制

1. 在 `agent/tool/tool.go` 新增可选接口，不修改现有 `Tool` 接口签名（向后兼容全部内置工具与外部 MCP 工具）：
   ```go
   // ApprovalClassifier 由高危/有副作用工具可选实现，声明调用前需人工审批。
   type ApprovalClassifier interface {
       RequiresApproval() bool
   }
   ```
2. 在 `config` 新增扁平配置项 `approval_required_tools`（环境变量 `APPROVAL_REQUIRED_TOOLS`，逗号分隔工具名，默认空），允许运维侧对任意内置或外部 MCP 工具强制开启审批，无需改代码。
3. 判定优先级：**`tool_allowlist`（ADR-0022）先于审批**——不在白名单内的工具直接治理终止，不进入审批流（避免提示注入刷爆人工审批队列）。

### 决策 3：步骤级 Checkpoint 覆盖「单轮多工具局部断点」防重跑

一次 LLM 响应可能同时返回多个 `ToolCalls`（例如 `[calculate, write_action]`）。若第 1 个工具已成功执行、第 2 个工具触发审批，Checkpoint 必须记录：

- 当前 `Step`、`Turns`（已包含第 1 个工具的 `role: "tool"` 结果）、累计 `TotalTokens`、`ToolCalls`；
- `PendingCalls`（尚未执行的剩余调用切片 `resp.ToolCalls[i:]`，首元素即待审批的 `tc`）。

恢复执行时，`agent.RunWithOptions` 先消费 `InitialCheckpoint.PendingCalls`：对首元素应用 `ApprovalDecision`，再继续执行后续 `PendingCalls`，全部完成后再递增 `step++` 发起下一轮 LLM 调用。**已执行完成的工具绝不重跑。**

### 决策 4：拒绝审批默认「错误喂回模型」，支持可选直接中止

`ApprovalDecision` 提供 `AbortOnReject bool`（默认 `false`）：

- `AbortOnReject == false`（默认）：延续本仓 `Errors-As-Messages` 哲学（ADR-0013），将 `"error: tool call rejected by user: <reason>"` 作为 `role: "tool"` 消息喂回模型，让模型改用只读方案或向用户说明无法执行。
- `AbortOnReject == true`：直接返回 `agent.ErrApprovalRejected`，由 `worker/terminal.go` 映射为粗粒度终态 `"approval rejected"` 并经 `store.Complete` 落盘。

### 决策 5：保持 `store` 零内部依赖与 400 行文件预算

- `store` 包在 `architecture_test.go` 中的白名单为 `{}`（叶子包），禁止 import `llm` 或 `agent`。因此 `store.CheckpointRecord.PayloadJSON` 以透明 `[]byte` / `string` 持久化，编解码由 `worker/checkpoint.go` 负责。
- 新增独立接口 `store.CheckpointStore`（仿照 `store.SessionStore` 模式），通过类型断言在 `worker` 与 `api` 层按需启用，不破坏既有 `TaskStore` mock 测试。
- 严格采用同包拆分防膨胀：`store/checkpoint.go`、`store/sql_checkpoint.go`、`agent/checkpoint.go`、`worker/checkpoint.go`、`api/approval_handler.go`，确保 `worker/pool.go`（现 399 行）与 `store/sql.go`（现 380 行）均不突破 400 行红线。

### 决策 6：对外契约脱敏与并发幂等

- `Task` 新增可选字段 `PendingApproval *ApprovalSummary`（仅含 `call_id`、`tool` 与截断至 ≤512 字节的 `arguments_preview`），不暴露任何上游原始响应体或密钥。
- 新增业务路由 `POST /tasks/{id}/approve`，走完整中间件链（`Recover → RequestID → Limit → Auth`）。并发重复提交或 `call_id` 不匹配时由存储层 CAS 拦截并返回 `409 Conflict`。
- SSE 流（`GET /tasks/{id}/events`）新增 `event: approval_required`，使流式客户端即时感知挂起状态并释放连接或弹窗确认。
- 崩溃恢复升级：`RecoverTasks` 发现僵尸 `running` 任务时，若 `task_checkpoints` 存在有效断点且 `pending_call_id == ""`，重置为 `pending` 从断点续跑；无有效断点时维持原逻辑标为 `failed`（`server restarted unexpectedly`）。
- `/metrics` 新增 `agent_tasks_waiting_approval`：与 `agent_tasks_pending` 同一手法，在 scrape 时刻实时读存储统计 `status='waiting_approval'` 数量（未装配数据源时不输出，读失败退化为 `-1`），不使用镜像计数。任务守恒不变式随之扩展为 `submitted - done - failed = running + pending + waiting_approval`。

---

## 被否决的方案

| 方案 | 否决理由 |
| --- | --- |
| 在 `Tool.Execute` 内用 Go channel 阻塞等待人工审批 | 占死 `worker_concurrency` 槽位，且进程重启即丢失审批上下文，无法满足生产长任务要求 |
| 引入 Temporal / Restate 外部工作流引擎 | 违背本仓「零不必要外部依赖、单节点纯 Go 自包含」定位（ADR-0004）；用 SQLite WAL 状态机 + Checkpoint 即可清晰验证同等架构思想 |
| 把 `Checkpoint` 结构体直接定义在 `store` 并 import `llm` | 破坏 `architecture_test.go` 中 `store` 的零内部依赖 DAG 门禁 |
| 拒绝审批一律强制失败 | 丧失 Agent 降级改道能力，违背既有 `Errors-As-Messages` 设计哲学 |

---

## 后果

- **正向**：
  - 补齐企业级 Agent Runtime 的两大核心短板：步骤级持久化恢复（Durable Execution）与高危工具人工审批（HITL）。
  - 挂起任务零 goroutine 占用，审批并发由存储层 CAS 严格保序。
  - 完全零新增第三方依赖，严格守住现有 AST DAG 与 400 行文件预算门禁。
- **负向 / 边界**：
  - 每步落盘 `task_checkpoints` 增加少量 SQLite 写入开销（WAL 模式下亚毫秒级，可接受）。
  - 本期不实现审批超时自动取消的后台定时器（留待后续结合租约/定时巡检扩展）。

---

## 验证

- `GOWORK=off go test -race ./agent/... ./store/... ./worker/... ./api/... -count=1`
- 核心场景测试：
  1. 多工具局部断点防重跑（`[calculate, risky_tool]` 审批恢复后 `calculate` 仅执行 1 次）；
  2. 10 并发 `POST /tasks/{id}/approve` 竞态（恰好 1 个 `202`，9 个 `409`）；
  3. `worker_concurrency=1` 下任务 A 挂起审批期间，任务 B 正常完成（验证槽位释放）；
  4. SQLite 崩溃恢复从 `step=1` 断点续跑而非从 `step=0` 重跑；
  5. `POST /tasks/{id}/cancel` 对 `waiting_approval` 返回 `409`（取消只作用于 `running`），状态不被改动；
  6. `agent_tasks_waiting_approval` 在任务挂起时为 `1`、批复回到 `pending` 后归 `0`（读存储而非镜像计数）。
- 门禁全绿：`GOWORK=off go test . -run 'TestArchitecture_' -count=1`、`python3 scripts/check_repo_hygiene.py --all`、`python3 scripts/check_repo_structure.py --all`。
