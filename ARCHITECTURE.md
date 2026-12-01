# ARCHITECTURE — agent-runtime

> 架构总览文档。回答三个核心问题：**实现了什么 Agent**、**基于什么架构**、**借鉴了什么**。
> 维护规则：随架构演进更新；重大变更须同步对应 ADR 与 `README.md`。
> 适用范围：当前主线（`master`，P1–P13 全部交付）。

---

## 0. 项目定位（一句话）

**一个高并发异步任务执行后端服务，内嵌一个 ReAct 式工具调用单智能体（tool-calling agent）。**
客户端 `POST /run` 提交 prompt → 服务落库入队（202）→ Worker Pool 内一个 worker 跑
`think → call tool → observe` 多步循环调用 DeepSeek → 客户端轮询或 SSE 取结果。

> 同名澄清：本项目**不是** GitHub 上 `NabilAziz99/agent-runtime`（那是 Python 移植 Claude Code 多智能体树、基于 LangChain）。本仓是 **Go 自研、后端化、单智能体、标准库优先** 的运行时。

---

## 1. 实现的 Agent（What Agent）

| 维度 | 说明 |
|---|---|
| **类型** | ReAct 式单智能体（非多智能体派发树，无子智能体生成） |
| **认知循环** | `think → call tool → observe` 多步闭环（`agent/engine.go`），`maxAgentSteps=5` 上限防无限工具环 |
| **内置工具** | `calculate`（自研递归下降 AST 算术求值，**不用 eval**，防代码注入）、`current_time`（IANA 时区）；P5 起增加 `search_docs`（混合检索即工具） |
| **执行形态** | 被 Worker Pool 并发调度的**后端服务**智能体，而非交互式 CLI / 本地 Agent |
| **对外契约** | 任务状态机 `pending → running → done/failed`；`POST /run` 提交、`GET /tasks/{id}` 轮询、`GET /tasks/{id}/events` SSE 流式 |
| **服务端能力（单节点参考实现）** | 用户主动取消（context 物理中断上游）、掉电崩溃恢复、SSE 原生 token 级打字机、多轮会话状态机、滑动窗口上下文压缩、上游限流指数退避与 Retry-After 尊重、Token 成本计量持久化、独立诊断端口（pprof） |

**最小可信定义**：多步工具调用循环即 agent 的实质（ADR-0008 双镜论证）——区别于"LLM 聊天的异步封装"，使 "agent" 名副其实。

---

## 2. 基于的架构（What Architecture）

### 2.1 技术基座

- **Go 1.26.5**（`go.mod` 声明；Dockerfile 构建镜像仍为 `golang:1.24-alpine` + `GOTOOLCHAIN=auto` 自动升版）；**标准库优先**（`net/http` / `embed` / `go/parser` / `httptest` / `crypto/subtle`）+ `slog`。
- opt-in 第三方依赖仅限 ADR 显式批准项：`modernc.org/sqlite`（ADR-0010，纯 Go 无 CGO）、OpenTelemetry（ADR-0023）、`prometheus/client_golang` 与 `google/uuid`（ADR-0025）。

### 2.2 分层拓扑（Clean Architecture + 依赖倒置）

严格单向 DAG，`api` 层仅依赖接口、不反向依赖 `worker`；根级 `architecture_test.go`
用 `go/parser` 扫描全仓锁定 import 白名单，并强制生产文件 ≤ 400 行、测试 ≤ 800 行。

```
                          main (组合根：配置加载 → 依赖组装 → 优雅停机)
                             │
            ┌────────────────┼────────────────┐
            ▼                ▼                ▼
        ┌─────────┐     ┌─────────┐      ┌─────────┐
        │   api   │     │ worker  │      │  store  │
        └────┬────┘     └────┬────┘      └─────────┘
             │(仅依赖接口)    │(调度)
             ▼               ▼
        ┌────────────────────────┐
        │         agent          │  (认知内核：Engine / TraceStep / Buffer)
        └───────────┬────────────┘
                    ▼
        ┌────────────────────────┐
        │       agent/tool       │  (工具注册表与实现：calculate / time / search_docs)
        └───────────┬────────────┘
                    ▼
        ┌────────────────────────┐
        │          llm           │  (底层模型协议：ChatWithTools / Stream，OpenAI 兼容)
        └────────────────────────┘

   retrieval/  (独立顶层：FTS5 + vec0 + RRF 混合检索，零反向依赖)
   metrics/    (leaf：Prometheus 官方客户端指标 + 任务耗时直方图)
   obs/        (leaf：OpenTelemetry GenAI span 装饰器与 OTLP 导出)
   config/     (leaf：扁平配置解析，环境变量 > config.yaml > 默认值)
   prompts/    (版本化系统提示词，go:embed 内嵌)
```

### 2.3 包职责契约

| 包 | 领域定位 | 核心职责 | 允许依赖的内部包 |
|---|---|---|---|
| `llm/` | 模型协议适配 | OpenAI 兼容 HTTP 通信，提供 `ChatWithTools` / `ChatWithToolsStream` | 零内部依赖（纯标准库） |
| `agent/tool/` | 工具系统 | `Tool` 接口、参数解析与执行，内置 `calculate` / `current_time` | `llm/` |
| `agent/` | 认知内核 | `TraceStep`、`traceBuffer`、`Engine`（ReAct 循环）、步骤回调、步骤级断点与人工审批挂起/续跑（`ApprovalClassifier` / `ApprovalRequiredError`） | `llm/`, `agent/tool/` |
| `store/` | 任务状态持久化 | `TaskStore` / `SessionStore` / `CheckpointStore` 接口、内存与 SQLite 双实现（含 `task_checkpoints` 表与 `waiting_approval` 状态机） | 零内部依赖 |
| `worker/` | 并发调度器 | `Pool`（Goroutine 池）、抢占、超时、取消树、状态流转、治理终态归因、断点编解码与审批挂起（挂起即让出槽位） | `store/`, `agent/`, `metrics/`, `obs/` |
| `api/` | HTTP 接入与网关 | 路由中间件链、JSON 契约、`TaskRunner` 消费者接口、人工审批端点与 SSE `approval_required` 事件、Demo | `store/`, `agent/`, `metrics/` |
| `obs/` | 可观测装饰层 | `invoke_agent`/`chat`/`execute_tool` span、traceparent 提取、OTLP/HTTP 导出 | `agent/`, `agent/tool/`, `llm/` |
| `mcp/` | 协议接入层 | stdio JSON-RPC 的 initialize/tools/list/tools/call；Server 暴露本地工具，Client 把远端工具包装成 `tool.Tool` | `agent/tool/`, `llm/` |
| `retrieval/` | 混合检索 | FTS5 词法 + vec0 向量 KNN + RRF 融合 | `llm/`（embed 客户端） |
| `main.go` | 组合根 | 读取配置、依赖注入组装、优雅停机 | 全部包 |

### 2.4 关键子系统

- **事务性持久队列（削峰）**：`store.TaskStore.ClaimNext` 用 SQLite WAL 下 CAS 原子抢占
  （`status='running' WHERE id=? AND status='pending'`）；`worker.Pool` 持有无缓冲通知信标
  `wakeUp chan struct{}` 做 Push-Notify 唤醒；`max_queue_size`（默认 10,000）把突发流量挡在队列层，超限仍快速返回 503（不承诺零丢单）。
- **SSE 原生打字机流式**：`llm.Client.ChatWithToolsStream` 逐行解析上游 SSE 并组装分块工具参数；
  `agent.RunWithOptions` 引入 `OnDelta` 回调；`TraceBuffer` 支持 `AppendDelta` 与 `SubscribeEvents` 双轨广播；
  `api/events.go` 实时下发 `event: delta`，首字延迟（TTFT）降至数百毫秒。
- **多轮会话状态机**：`store.SessionStore` 抽象（`sessions` / `session_messages` 表 + 复合索引）；
  `POST /run` 可绑定 `session_id`，打破单轮任务孤岛。
- **纯算法滑动窗口压缩**：`agent.CompactMessages` 无堆逃逸 Token 估算，首尾强锚定（System 提示 + 最新一轮），
  中间轮次按 User 边界逐步折叠并插入系统注记，循环到落入预算或中间轮次耗尽；**零 LLM 调用开销**缓解 Context Window 膨胀。
- **步骤级断点与 HITL 审批（Durable Execution）**：`agent` 在每轮工具执行前判定审批（工具可选实现 `tool.ApprovalClassifier`，配置 `approval_required_tools` 兜底），
  命中即返回 `ApprovalRequiredError` 并携带「已执行工具结果 + 剩余 `PendingCalls`」的断点；`worker` 单事务落盘 `task_checkpoints` 并把任务迁移为
  **非终态** `waiting_approval`，随即让出 worker 槽位（`agent_tasks_running` -1，零 goroutine 占用）；人工 `POST /tasks/{id}/approve` 经
  存储层 CAS（`status='waiting_approval' AND pending_call_id=?`）消费决议后切回 `pending` 并 `Enqueue`，`agent.RunWithOptions` 从断点续跑，
  **已执行完的工具绝不重跑**。白名单（ADR-0022）优先于审批，拒绝默认按 Errors-As-Messages 喂回模型（ADR-0027）。
- **可观测性与诊断**：`/metrics` 由 Prometheus 官方 Go 客户端暴露 `agent_tasks_*`、`agent_llm_*`、`agent_governance_*` 计数与 `agent_task_duration_seconds` 终态直方图（ADR-0025）；`tasks` 表持久化单任务 `prompt_tokens`/`completion_tokens`；可选 OTLP 链路追踪（ADR-0023）输出 `invoke_agent → chat → execute_tool` span 树，零内容采集；`/healthz` 存活探针；独立端口/mux 提供 `/debug/pprof/*` 性能分析；指标仅暴露聚合计数，不含任务内容或上游响应体。

### 2.5 指标与不变式（`/metrics`）

由 Prometheus 官方 Go 客户端暴露（ADR-0025）；指标只含聚合计数，绝不含任务内容或上游响应体。

| 指标 | 类型 | 含义 |
| --- | --- | --- |
| `agent_tasks_submitted` | counter | 累计提交任务数 |
| `agent_tasks_running` | gauge | 当前在飞任务数（抢占 +1，终态 −1；上限 `worker_concurrency`） |
| `agent_tasks_pending` | gauge | 当前排队积压数（scrape 时实时读存储；未装配数据源时不输出） |
| `agent_tasks_waiting_approval` | gauge | 当前挂起等人工审批数（scrape 时实时读存储；未装配数据源时不输出） |
| `agent_tasks_done` / `agent_tasks_failed` | counter | 累计成功 / 失败数 |
| `agent_tasks_recovered` | counter | 崩溃恢复重灌的 pending 任务数（不计入 running） |
| `agent_llm_retries_total` | counter | 上游限流/5xx 重试次数 |
| `agent_llm_prompt_tokens_total` / `agent_llm_completion_tokens_total` | counter | 累计 Token 消耗 |
| `agent_governance_budget_exceeded_total` / `agent_governance_tool_denied_total` | counter | 运行时治理拦截数（ADR-0022） |
| `agent_task_duration_seconds` | histogram | 任务端到端耗时，`status` 标签区分 `done`/`failed` |

**任务守恒不变式**：`submitted - done - failed = running + pending + waiting_approval`。
三个非终态口径互斥且穷尽——`running` 是被抢占在跑、`pending` 在排队、`waiting_approval` 已落盘断点并让出槽位
（不占 `worker_concurrency`）。`running` 恒 `<= worker_concurrency`：`running` 逼近上限而 `pending` 持续增长说明
消费者不足；`waiting_approval` 持续增长说明瓶颈在审批侧（扩容 worker 只会白跑）。

两个实时 gauge（`pending` / `waiting_approval`）读失败时取 `-1`（未知），其余指标照常输出；数据源未装配时该指标不输出。
实现见 `metrics/metrics.go`（`liveGaugeCollector` + `Set*Source` 回调，metrics 不 import store）。

---

## 3. 借鉴了什么（What It Borrowed）

> 原则：**借鉴工程哲学与成熟模式，而非照搬实现**。刻意复制的是架构范式，差异化的才是本项目价值。

| 借鉴来源 | 借鉴了什么 | 本项目落地 / 关键取舍 |
|---|---|---|
| **ReAct（Yao et al., 2022）** | `think → act → observe` 多步认知循环范式 | `agent/engine.go` 循环，`maxAgentSteps` 封顶（ADR-0008） |
| **Pi Agent（`earendil-works/pi`）** | 内核最小化、工具三层递进、errors-as-messages 工程哲学 | ADR-0013 据 Pi 的 `ARCHITECTURE.md` 重构出独立 `agent/` 内核与 `tool/` 插件库；**明确不复制** Pi 的 TUI / 会话树 / 双向 WebSocket——本仓定位高并发异步服务，无状态轮询更合适 |
| **自建知识库 Agent SDK 规范** | vault 内 `01-Rules/AGENT-SDK-PATTERNS.md`、`08-Projects/Pi-Agent/ARCHITECTURE.md`、`01-Rules/LAYERED-ARCHITECTURE.md` | 支撑分层解耦、工具错误绝不打断循环（回喂模型）、消费者定义接口、行数门禁等决策（ADR-0013 即据此审视） |
| **Claude Code 上下文压缩思路** | compaction 概念（首尾锚定、防窗口爆炸） | **关键分歧**：Claude Code 用 LLM 摘要式压缩；本项目 ADR-0020 改用**纯算法确定性滑动窗口**（零额外网络 / 无幻觉） |
| **OpenAI function calling 线协议** | 工具调用 wire 结构 | 复用 `llm` 包已有 OpenAI 兼容结构，未引入新依赖（ADR-0008） |
| **混合检索标准做法** | FTS5 BM25 词法召回 + vec0 向量 KNN + RRF 倒数排名融合 | `retrieval/` 独立实现；ADR-0018 成对受控评测实证：混合组跨文档综合题成功率 33.3% → 100% |
| **Clean Architecture / DIP** | 高层不依赖低层细节；Go "accept interfaces, return structs" | `api` 仅依赖 `TaskRunner` 接口，`worker` 不反向依赖 `retrieval` |
| **SQLite WAL 事务队列** | 原子抢占 + 持久化削峰的成熟模式 | `store/sql.go` CAS 抢占 + 崩溃恢复重灌（ADR-0015） |

---

## 4. 设计权衡（为什么这样选）

- **单智能体 vs 多智能体树**：本仓是后端服务，高并发异步执行是核心价值；多智能体派发（如 Claude Code 树）更适合交互式 IDE 场景，故不引入，保持无状态轮询架构（ADR-0005 / ADR-0012）。
- **纯算法压缩 vs LLM 摘要压缩**：避免额外网络延迟、递归调用故障面与幻觉风险，换取确定性、零成本、可重放（ADR-0020）。
- **标准库优先 vs 引入框架**：降低供应链与 CGO 复杂度，依赖图可控，配合 `architecture_test.go` 体积门禁防腐化。
- **消费者定义接口**：`api` 包声明 `TaskRunner`（仅 `Enqueue` / `Trace`），`*worker.Pool` 隐式实现，`api` 层可无真实池做轻量单测。

---

## 5. 相关文档索引

- 决策记录：`docs/adr/0001`（项目定位）、`0002`（Worker Pool）、`0008`（Agent 工具循环）、
  `0013`（分层解耦，Pi 哲学）、`0015`（崩溃恢复）、`0016`（SSE 流式）、`0017/0018`（检索与评测）、
  `0019`（事务队列与流式推断）、`0020`（会话状态机与压缩）、`0021`（上游限流退避、Token 成本可观测与诊断端口）、
  `0022`（运行时治理与轨迹评测）、`0023`（OTel 追踪）、`0024`（鉴权与限流基线）、`0025`（Prometheus 与 UUIDv7）、
  `0026`（MCP 接入）、`0027`（步骤级断点与 HITL 审批）、`0028`（沙箱工具执行）。
- 实施计划：`docs/plan/implementation_plan_p1.md` … `p14_sandbox.md`（历史归档，按阶段编号）。
- 评测实证：`docs/eval/`（检索对照 `*-r3.md`、Agent 轨迹 `2026-11-30-*`）。
- 索引式总导航：`docs/README.md`；运行、配置与 API 契约详见 `README.md`。
