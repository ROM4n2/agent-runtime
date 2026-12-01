# Agent Runtime

[![CI](https://github.com/ROM4n2/agent-runtime/actions/workflows/ci.yml/badge.svg)](https://github.com/ROM4n2/agent-runtime/actions/workflows/ci.yml)
[![Go](https://img.shields.io/badge/Go-1.26%2B-00ADD8?logo=go&logoColor=white)](https://go.dev/)
[![License: MIT](https://img.shields.io/badge/License-MIT-yellow.svg)](./LICENSE)
[![Go Report Card](https://goreportcard.com/badge/github.com/ROM4n2/agent-runtime)](https://goreportcard.com/report/github.com/ROM4n2/agent-runtime)

异步任务 + Worker Pool + LLM Agent 的 Go 后端服务。客户端提交 prompt，服务异步调用 DeepSeek：
worker 以 **think → call tool → observe** 的多步认知循环执行 agent（内置 `calculate` / `current_time` / `search_docs` 工具），
通过轮询或 SSE 获取结果；同时实现 **MCP stdio Server/Client**（ADR-0026），可把工具面接到外部 Agent 生态。
支持用户主动取消、掉电崩溃恢复、FTS5+vec0 RRF 混合知识检索、SQLite WAL 事务持久队列削峰、SSE 原生打字机流式推断、多轮会话状态机与纯算法滑动上下文安全压缩。

> **文档导航**：[架构总览](ARCHITECTURE.md) · [文档索引](docs/README.md) · [工程笔记](docs/ENGINEERING-NOTES.md) · [ADR 决策记录](docs/adr/) · [贡献指南](CONTRIBUTING.md) · [安全策略](SECURITY.md) · [变更日志](CHANGELOG.md)

## Architecture

```text
客户端                     服务器
  │ POST /run (prompt, opt:session_id)
  │───────────────────────→│ api: store.CreateInSession → task_id, session_id (202)
  │                         │         ▼
  │                         │   Transactional Queue (SQLite WAL / Memory)
  │                         │   Push-Notify (wakeUp beacon)
  │                         │         ▼
  │                         │  [worker 1] ... [worker N] (concurrency configurable)
  │                         │   tasks.ClaimNext (atomic pending→running)
  │                         │         ▼
  │                         │   assembleSessionMessages:
  │                         │     SessionStore.GetSessionMessages ⇄ CompactMessages
  │                         │         ▼
  │                         │   runAgent: ChatWithToolsStream ⇄ 工具(calc/time/search_docs)
  │                         │         │      ▼ onDelta
  │                         │         │   TraceBuffer.AppendDelta
  │                         │         ▼
  │                         │   store.Complete → done / failed
  │                         │   recordSessionTurn → SessionStore (user + assistant)
  │ GET /tasks/{id} 轮询    │
  │───────────────────────→│ api: store.Get(id) → Task JSON (200)
  │ GET /tasks/{id}/events  │
  │───────────────────────→│ SSE: event: delta (打字机) + step + done
  │ POST /tasks/{id}/cancel │
  │───────────────────────→│ api: Pool.Cancel → context 物理中断上游
  │ POST /tasks/{id}/approve│
  │───────────────────────→│ api: ResolveApproval → Enqueue（从断点续跑）
  │ GET /sessions/{id}      │
  │───────────────────────→│ api: SessionStore.GetOrCreateSession → Session JSON (200)
  │ GET /sessions/{id}/msgs │
  │───────────────────────→│ api: SessionStore.GetSessionMessages(limit) → Messages (200)
```

> 中间件链：`Recover → RequestID → 限流(20/s, 突发40) → 鉴权(Bearer)`。
> 生产必须设 `API_AUTH_KEY` 开启鉴权；未设置时服务默认拒绝启动（fail closed），
> 仅本地演示可显式加 `-dev` 放行。
>
> 路由分两组：业务路由（`POST /run`、`GET /tasks/{id}`、`POST /tasks/{id}/cancel`、
> `POST /tasks/{id}/approve`、`GET /tasks/{id}/events`）走完整中间件链；
> 运维/演示路由（`GET /healthz`、`GET /metrics`、`GET /`）只走 `Recover → RequestID`，
> 保证探活与指标抓取不被限流或鉴权挡住。

## Quick Start

### 配置密钥

三种配置方式，**进程环境变量 > 项目根 `.env` > `config.yaml` > 默认值**：

```powershell
# 方式一：.env（推荐；只填未设置的变量，已在 .gitignore 中）
Copy-Item .env.example .env   # 然后填 DEEPSEEK_API_KEY
go run . -eval -group agent -set eval/tasks/agent_v1.json -repeat 1
```

```powershell
# 方式二：环境变量
$env:DEEPSEEK_API_KEY = "sk-你的key"
$env:API_AUTH_KEY = "你的服务端密钥"   # 生产必填；本地不设时需加 -dev
go run . -dev   # 仅本地演示：允许空 API_AUTH_KEY
```

```powershell
# 方式三：配置文件（推荐长期本地开发）
Copy-Item config.yaml.example config.yaml   # 然后填真实值
go run .
```

`.env` 支持 `KEY=VALUE`、`#` 注释、`export` 前缀与单/双引号；不展开 `${VAR}`。语法错误会让启动失败，不会留下半份环境。

`config.yaml` 已被 `.gitignore` 忽略。只支持扁平的 `key: value`，解析到嵌套或未知 key 会直接启动失败，不静默忽略。已支持 21 项配置：`deepseek_api_key`、`api_auth_key`、`model`、`db_path`、`task_timeout_seconds`、`embed_base_url`、`embed_api_key`、`embed_model`、`embed_dim`、`max_queue_size`、`worker_concurrency`、`max_context_tokens`、`session_history_limit`、`pprof_addr`、`max_task_tokens`、`max_tool_calls`、`tool_allowlist`、`approval_required_tools`、`otel_endpoint`、`otel_service_name`、`otel_sample_ratio`：

```yaml
deepseek_api_key: "sk-你的key"
api_auth_key: "你的服务端密钥"
model: "deepseek-flash" # 可选：默认 deepseek-flash，环境变量 MODEL 优先级更高
db_path: "" # 可选：填 SQLite 文件路径（如 agent-runtime.db）即启用持久化，留空用内存存储
task_timeout_seconds: 30 # 可选：单次任务 LLM 调用超时（正整数，0=默认 30s）
max_queue_size: 10000 # 可选：最大允许排队积压的任务数（超出返回 503），默认 10000
worker_concurrency: 3 # 可选：后台并发 Worker 数量（正整数，默认 3），环境变量 WORKER_CONCURRENCY 优先级更高
max_context_tokens: 16000 # 可选：会话多轮对话上下文 Token 预算上限（正整数，默认 16000），环境变量 MAX_CONTEXT_TOKENS 优先级更高
session_history_limit: 100 # 可选：组装会话历史时拉取的最大消息条数（正整数，默认 100），环境变量 SESSION_HISTORY_LIMIT 优先级更高
pprof_addr: "" # 可选：非空则在独立端口暴露 /debug/pprof（如 127.0.0.1:6060）；空 = 关闭，环境变量 PPROF_ADDR 优先级更高
max_task_tokens: 0 # 可选：单任务 token 上限（0=不限，ADR-0022）；环境变量 MAX_TASK_TOKENS
max_tool_calls: 0 # 可选：单任务工具调用上限（0=不限）；环境变量 MAX_TOOL_CALLS
tool_allowlist: "" # 可选：逗号分隔工具白名单（空=全部允许）；环境变量 TOOL_ALLOWLIST
approval_required_tools: "" # 可选：逗号分隔需人工审批的工具名（空=不强制，ADR-0027）；环境变量 APPROVAL_REQUIRED_TOOLS
otel_endpoint: "" # 可选：OTLP/HTTP 端点（如 http://127.0.0.1:4318）；空=关闭追踪，ADR-0023
otel_service_name: "agent-runtime" # 可选：trace 的 service.name
otel_sample_ratio: 1.0 # 可选：[0,1] 根 span 采样率；生产建议 0.1
# embed_* 四项为检索功能的向量通道配置（ADR-0017），全部留空 = 纯词法检索（lexical）
# 本地 Ollama 等免密向量引擎无需鉴权时，embed_api_key 可以留空
embed_base_url: "http://localhost:11434/v1" # OpenAI 兼容 embeddings 端点
embed_api_key: "" # 远端引擎需鉴权时填写，本地 Ollama 留空
embed_model: "nomic-embed-text:latest"
embed_dim: 768 # 向量维度，0=不建向量索引
```

没有配置文件也没设环境变量时，服务会打印错误并以退出码 1 退出。

### CLI 子命令（运维与离线对照）

服务支持两条短路退出的 CLI 子命令，不占用主服务监听端口：

```powershell
# 1. 离线构建/全量重建检索索引（对指定语料目录切分分块并建库）
go run . -index docs

# 2. 自动化对照评测 Harness（ADR-0018：成对受控，单命令跑完 30 题 × 3 次重复并落盘 Markdown/JSON 报表）
# 词法基线组（FTS5 词法召回）：
go run . -eval -group lexical -repeat 3 -template eval-template-v2

# 混合召回组（本地 Ollama 768 维向量 + FTS5 BM25 + RRF 融合倒数排序）：
$env:EMBED_BASE_URL="http://localhost:11434/v1"; $env:EMBED_MODEL="nomic-embed-text:latest"; $env:EMBED_DIM="768"
go run . -eval -group hybrid -repeat 3 -template eval-template-v2

# 3. Agent 轨迹评测（ADR-0022）：工具选择/答案片段/禁止项，repeat 才有 pass^k 意义
go run . -eval -group agent -set eval/tasks/agent_v1.json -repeat 3 -out docs/eval -eval-min-pass 0.6

# 4. MCP stdio 服务端：把内置工具（calculate / current_time）按 MCP 协议暴露给本地客户端
#    注意：服务端模式无鉴权、无工具白名单，只应被本机受信任进程拉起。
go run . -mcp-server

# 5. MCP 客户端：启动外部 Server，把其工具注入 Worker Pool（命令行支持引号包裹，含空格路径请加引号）
#    仓库不随附示例 server，请替换成任意实现 MCP stdio 的 server；
#    与内置工具同名的远端工具会被跳过并告警（不静默覆盖，见 ADR-0026）。
go run . -mcp-upstream "node /path/to/your-mcp-server.js" -dev
```

### Docker

```powershell
docker build -t agent-runtime .
docker run -e DEEPSEEK_API_KEY=sk-你的key -e API_AUTH_KEY=你的服务端密钥 -p 8080:8080 agent-runtime
```

### 验证

```powershell
# 提交任务
Invoke-RestMethod -Uri http://localhost:8080/run -Method Post `
  -ContentType 'application/json' `
  -Body ([System.Text.Encoding]::UTF8.GetBytes('{"prompt":"用一句话解释goroutine"}'))

# 查询结果（task_id 换成实际返回的值）
Invoke-RestMethod -Uri http://localhost:8080/tasks/1

# 存活探针
Invoke-RestMethod -Uri http://localhost:8080/healthz

# 指标
Invoke-RestMethod -Uri http://localhost:8080/metrics

# 浏览器打开 http://localhost:8080 使用单页 Demo
```

## API

| Method | Path                      | 说明                         | Request Body                          | Response                                                                                                       |
| ------ | ------------------------- | ---------------------------- | ------------------------------------- | -------------------------------------------------------------------------------------------------------------- |
| POST   | `/run`                    | 提交任务（支持可选绑定会话） | `{"prompt":"...","session_id":"..."}` | `202 {"task_id":"1","session_id":"..."}`                                                                       |
| GET    | `/tasks/{id}`             | 查询状态（轮询）             | -                                     | `{"id":"1","status":"done","prompt":"...","result":"...","error":"","prompt_tokens":11,"completion_tokens":5}` |
| POST   | `/tasks/{id}/cancel`      | 主动取消在飞（`running`）任务 | `{"reason":"user_aborted"}`（可选）   | `202 {"id":"1","status":"canceling"}`；任务不在飞（含 `waiting_approval`）返回 `409`，放弃挂起任务请走 `/approve` |
| POST   | `/tasks/{id}/approve`     | 人工审批批复（HITL，ADR-0027） | `{"call_id":"call_2","approved":true,"reason":"ok"}` | `202 {"id":"1","status":"pending"}`；非挂起态 / `call_id` 不匹配返回 `409`，缺 `call_id` 返回 `400` |
| GET    | `/tasks/{id}/events`      | SSE 实时流式推送             | -                                     | `text/event-stream`：`event: delta` (打字机增量) / `event: step` / `event: done`；挂起等审批时下发 `event: approval_required` |
| GET    | `/sessions/{id}`          | 获取会话元数据               | -                                     | `200 {"id":"sess_1","created_at":"...","updated_at":"..."}`                                                    |
| GET    | `/sessions/{id}/messages` | 获取会话多轮历史             | `?limit=N`（可选，默认 100）          | `200 [{"id":1,"role":"user","content":"..."},...]`                                                             |
| GET    | `/healthz`                | 存活探针                     | -                                     | `200 ok`（纯文本）                                                                                             |
| GET    | `/metrics`                | Prometheus 指标              | -                                     | `agent_tasks_*` / `agent_llm_*` 文本格式                                                                       |
| GET    | `/`                       | 单页 Demo                    | -                                     | `text/html` 页面                                                                                               |

Status 取值：`pending` → `running` → `done` / `failed`；另有非终态 `waiting_approval`（ADR-0027）：
命中 `approval_required_tools` 的工具调用会落盘步骤级断点、让出 worker 槽位并挂起，
人工 `POST /tasks/{id}/approve` 后回到 `pending` 并从断点续跑（已执行完的工具不重跑）。
挂起期间 `GET /tasks/{id}` 的 `pending_approval` 字段给出 `call_id` / `tool` / 截断至 512 字节的 `arguments_preview`。

并发执行数量通过 `worker_concurrency`（默认 3）弹性调节，超出部分排队（基于 SQLite WAL 事务队列削峰，`max_queue_size` 默认 10,000；`tasks(status, id)` 复合索引保证 `ClaimNext` 与 `PendingCount` 在积压时仍是索引查找而非全表扫描）。多轮对话自动基于 `max_context_tokens` 触发滑动窗口折半压缩。

## Observability

`GET /metrics` 由 Prometheus 官方 Go 客户端（`client_golang`，ADR-0025）暴露：任务生命周期、上游重试/Token 成本、运行期治理拦截计数（`agent_governance_budget_exceeded_total` / `agent_governance_tool_denied_total`），以及按终态分标签的 `agent_task_duration_seconds` 直方图。可观测性另有可选的 OTLP 链路追踪（ADR-0023）：设置 `otel_endpoint` 后输出 `invoke_agent → chat → execute_tool` span 树，零内容采集。

| 指标                                | 类型      | 含义                                                                |
| ----------------------------------- | --------- | ------------------------------------------------------------------- |
| `agent_tasks_submitted`             | counter   | 累计提交任务数                                                      |
| `agent_tasks_running`               | gauge     | 当前在飞任务数（**抢占 +1，终态 -1**；上限为 `worker_concurrency`） |
| `agent_tasks_pending`               | gauge     | 当前排队积压数（scrape 时实时读存储；未装配数据源时不输出）         |
| `agent_tasks_waiting_approval`      | gauge     | 当前挂起等人工审批数（scrape 时实时读存储；未装配数据源时不输出）   |
| `agent_tasks_done`                  | counter   | 累计成功完成数                                                      |
| `agent_tasks_failed`                | counter   | 累计失败数                                                          |
| `agent_tasks_recovered`             | counter   | 崩溃恢复重灌的 pending 任务数（回到 pending 排队，不计入 running）  |
| `agent_llm_retries_total`           | counter   | 累计上游 LLM 限流/5xx 重试次数（衡量上游稳定性）                    |
| `agent_llm_prompt_tokens_total`     | counter   | 累计消耗的 Prompt Token 数                                          |
| `agent_llm_completion_tokens_total` | counter   | 累计消耗的 Completion Token 数                                      |
| `agent_task_duration_seconds`       | histogram | 任务端到端耗时，`status` 标签区分 `done`/`failed`                   |

不变式：`submitted - done - failed = running + pending + waiting_approval`。
三个非终态口径互斥且穷尽：`running` 是被 worker 抢占在跑的任务，`pending` 是排队等待
抢占的任务，`waiting_approval` 是已落盘断点、让出槽位、正在等人批复的任务（不占
`worker_concurrency`）。`running` 恒 `<= worker_concurrency`；若 `running` 接近并发上限
而 `pending` 持续增长，说明消费者不足而非上游卡死；若 `waiting_approval` 持续增长，
说明瓶颈在审批侧（没人批），此时扩容 worker 只会白跑。

两个实时 gauge（`agent_tasks_pending` / `agent_tasks_waiting_approval`）读取失败时取
`-1`（未知），此时其余指标仍正常输出；数据源未装配时该指标不输出，避免暴露恒为 0 的假积压。

`GET /healthz` 返回 `200 ok`，仅表示进程存活，不涉及任务状态。

指标只暴露聚合计数，不含任务内容或上游响应体。

## Demo

启动后浏览器打开 http://localhost:8080 即可提交 prompt，页面会轮询展示状态演进
（`pending → running → done`）与最终结果。页面是零依赖单页，通过 `go:embed` 内嵌进二进制，
无需外部文件、可离线访问。

任务命中 `approval_required_tools` 时会挂起为 `waiting_approval`：页面实时弹出审批面板，
展示工具名、`call_id` 与截断后的 `arguments_preview`，并提供「批准执行」「拒绝并让模型改道」
「拒绝并中止任务」三个按钮；点击后携带已填的 Bearer Token 调用 `POST /tasks/{id}/approve`，
再继续轮询直到终态。除 1s 轮询外，页面还用带鉴权头的 `fetch` 读一次 SSE 流（`EventSource` 无法携带 `Authorization` 头），
以便在 `event: approval_required` 到达时立即弹出面板。

Token 框填一次就会存进浏览器 `localStorage`，下次打开自动回填，不必每次手输。
填的值必须与服务端 `api_auth_key` 一致，否则 `/run` 会返回 401。

## Testing

```powershell
GOWORK=off go test -race ./... -count=1  # 全量单测 + race 检测（不在此硬编码计数，实测基线见 docs/ENGINEERING-NOTES.md）
go test -bench=. -benchmem ./worker/ ./api/ # 基准测试
```

- **单测体系**：涵盖 14 个分层包，覆盖 store 状态机与 SessionStore 会话流、worker 并发与取消树、agent 认知循环与滑动窗口压缩、tool 注册表与 AST 算术求解器、retrieval 词法/向量/RRF 融合召回、mcp 协议握手、eval 自动化判题器。
- **静态架构与体积门禁**（`architecture_test.go`）：
  - **AST DAG 白名单**：用 `go/parser` 扫描全包 import 关系，严格锁死单向分层，杜绝跨层反向依赖（如 worker 严禁 import retrieval，api 严禁 import worker）；
  - **代码体积预算（Line Budget）**：强制生产 `.go` 文件 ≤ 400 行、测试文件 ≤ 800 行，多版本迭代防腐化。
- **HITL 与断点回归**（ADR-0027）：`agent/checkpoint_test.go` 锁死「同轮 `[calculate, write_action]` 挂起续跑后 `calculate` 只执行 1 次」；`worker/checkpoint_test.go` 验证 `worker_concurrency=1` 下挂起任务让出槽位、`step=1` 断点续跑不重放已完成步骤；`api/approval_handler_test.go` 验证 10 并发批复恰好 1 个 `202`、其余 `409`。
- **集成测试与压测实证**：`api/integration_test.go` 用 `httptest` 端到端验证 `POST /run → 轮询 → done`、SSE 流式事件与 Session 多轮交互；`api/loadtest_test.go`（32 并发 2000 提交）实测验证提交路径零丢单与亚毫秒分位延迟。
- **Benchmark**（本机 AMD Ryzen 9 8945HX，2026-11-30 实测）：
  - `BenchmarkSubmit` ≈ 3.5 µs/op（入队提交纯开销）
  - `BenchmarkSubmitParallel` ≈ 2.2 µs/op（并发提交）
  - `BenchmarkPoolEnqueue` ≈ 270 µs/op（含唤醒与队列争用，非纯调度开销）
  - `BenchmarkRunAgent` ≈ 1.3 µs/op（单步 agent 循环开销，不含模型调用）

## Agent 轨迹评测（2026-11-30，单次运行证据）

`eval/tasks/agent_v1.json` 共 25 条，覆盖单工具、无工具、禁止工具、多工具顺序、
负号/小数、工具失败与时区；DeepSeek Flash、`eval-template-v1`、seed=0、N=3：

| 指标 | 值 |
| --- | --- |
| pass@1 / pass^k | 1.00 / 1.00（75/75，仅代表当前任务集难度） |
| 首错分布 | none×75 |
| 延迟 P50 / P95 | 1381.0 / 2074.6 ms |
| 平均步数 / 工具调用 | 1.76 / 0.84 |
| token（prompt + completion） | 58474 + 4138 |

证据：`docs/eval/2026-11-30-agent25/2026-11-30-agent-r3.md`。`eval-min-pass` 可把
该结果接成 CI 门禁；仓库的 nightly `Agent Eval` workflow 用 Secret 注入密钥，
**密钥缺失时 `agent-eval` job 会被 `preflight` 判为 `skipped`（灰色、非通过），不再伪装成 pass（未运行≠通过）**。

**证据强度（务必与上面 1.00 一起读）**：

- 25 题中有 13 题只要求 `calculate` 一个工具且答案为短数值
  （a001、a006–a010、a015–a018、a021、a023、a025）；a002/a012/a024 的
  `expect_answer` 就是 prompt 要求包含的时区名，a021 的期望串
  `division by zero` 也已在 prompt 里给出——这几题的答案判据近乎恒真，
  实际约束主要来自 `expect_tools`；
- （2026-12-01 起）证据 JSON 逐任务明细已含 `RawAnswer` 与 `ToolTrace`（工具名/参数/结果），
  第三方可离线复核轨迹；仍缺的是任务集本身的强度（见上一条），需改题后重跑核定；
- 报表自身的结论节仍标注「待人工判定」。因此 1.00 应读作「当前任务集、单次 N=3
  运行下的通过率」，不是模型泛化能力的结论。

## 检索实证对照（Evaluation Benchmark）

依据 ADR-0018 成对受控设计，使用 30 题独立评测集（包含语料内直答 `in-corpus`、跨文档综合 `cross-chunk` 与语料外拒答 `out-of-corpus`）在 DeepSeek-V3 与 本地 Ollama `nomic-embed-text:latest`（768 维）下执行 N=3 重复实跑（每组 90 轮）：

| 对照组别     | 召回通道                  | 任务成功率 (中位数 [P25, P75]) | 引用命中率 (中位数) | 平均步数  | P50 延迟 (ms) | 真实 Token 成本 (p+c)        |
| ------------ | ------------------------- | ------------------------------ | ------------------- | --------- | ------------- | ---------------------------- |
| **Baseline** | 无检索（仅计算/时间）     | 0.00 [0.00, 0.00] (0/90)       | 0.00                | 2.00      | 4551.5        | 0 + 0 (not-wired)            |
| **Lexical**  | FTS5 trigram BM25         | 1.00 [0.00, 1.00] (61/90)      | 1.00                | 12.72     | 6412.5        | 1042K + 72K (llm-usage)      |
| **Hybrid**   | FTS5 + vec0 (768维) + RRF | **1.00 [0.25, 1.00] (67/90)**  | 1.00                | **11.84** | 6601.0        | **987K + 71K (-55K tokens)** |

> **实证结论**：混合检索使成功率绝对值提升 6.66%（P25 跃升至 0.25），跨文档综合题（如取消与重试联动、并发池与状态机解耦）成功率由 33.3% 跃升至 100%；同时因语义命中更精准，Agent 平均认知步数减少 0.88 步，单轮评测节省 54,608 个 Prompt Context Tokens，端到端延迟仅微增 188ms。

## Project Structure

```
agent-runtime/
├── main.go               # 守护进程入口：配置加载 → 依赖组装 → 优雅停机
├── pprof.go              # 诊断端点：/debug/pprof/*（独立端口与 mux，默认关闭）
├── cli.go                # 运维 CLI：-index 索引、-eval 评测、-mcp-server/-mcp-upstream
├── architecture_test.go  # 根级架构守卫：AST DAG 白名单 + 400 行体积预算门禁
├── api/                  # HTTP 传输层（依赖 agent、metrics、store）
│   ├── handler.go        # REST CRUD：/run、/tasks/{id}、/healthz、/metrics
│   ├── session_handler.go # REST 会话路由：/sessions/{id}、/sessions/{id}/messages
│   ├── events.go         # SSE 实时事件流（event: delta / step / done / approval_required）与写超时管理
│   ├── approval_handler.go # POST /tasks/{id}/approve 人工审批批复（ADR-0027）
│   ├── middleware.go     # Recover / RequestID / 令牌桶限流 / Bearer 鉴权
│   ├── demo.go / demo.html # go:embed 零依赖离线单页 Demo
├── agent/                # 认知内核（ReAct 循环，支持 context 抢占与 OnUsage 累加）
│   ├── engine.go         # Run / RunWithOptions 多步决策循环
│   ├── checkpoint.go     # 步骤级断点、ApprovalDecision 与人工审批挂起/续跑（ADR-0027）
│   ├── limits.go         # 单任务治理：token/工具调用预算与工具白名单（ADR-0022）
│   ├── compactor.go      # 纯算法无逃逸滑动窗口压缩器（轮次安全截断与折叠注记）
│   ├── trace.go          # 有界 TraceBuffer 环形缓冲与实时 TraceEvent 双轨广播
│   └── tool/             # 独立工具注册表与契约
│       ├── tool.go       # Tool、RetryableError、TerminalClassifier 解耦接口
│       ├── registry.go   # 工具注册表（Errors-As-Messages）
│       ├── calculate.go  # AST 递归下降算术求值器（防代码注入）
│       └── time.go       # IANA 时区解析时间工具
├── mcp/                  # MCP stdio 协议接入（ADR-0026）
│   ├── protocol.go       # JSON-RPC 2.0 类型与协议错误码
│   ├── server.go         # initialize/tools/list/tools/call 服务端
│   └── client.go         # 子进程握手、tools/list 发现、远端工具本地包装
├── worker/               # 任务调度执行层（Worker Pool，纯化并发池）
│   ├── pool.go           # Push-Notify 事务性抢占并发池、两阶段停机、排队排空
│   ├── cancel.go         # POST /tasks/{id}/cancel 抢占取消（解耦 pool.go 防体积膨胀）
│   ├── checkpoint.go     # 断点编解码、审批挂起与终态断点清理（ADR-0027）
│   ├── trace.go          # Trace 读取/订阅入口（自 pool.go 拆出以守住 400 行预算）
│   ├── usage.go          # Token 成本累加与持久化回写（无论任务成败均记录）
│   ├── terminal.go       # 任务终态归因（取消/超时/预算/白名单）与治理审计（ADR-0022/0024）
│   ├── session.go        # 会话多轮组装（历史拉取+上下文压缩）与轮次写回（防 pool.go 膨胀）
│   └── metrics.go        # 在飞 gauge 语义（抢占 +1，与终态 -1 严格成对）
├── retrieval/            # 混合检索即工具（独立领域包，零反向依赖）
│   ├── index.go          # 索引生命周期：Open、Close、CheckFresh、Rebuild
│   ├── schema.go         # SQLite DDL、FTS5 表结构与版本指纹
│   ├── search.go         # FTS5 BM25 词法召回与 RRF 融合排序
│   ├── vector_search.go  # vec0 向量 KNN 检索与距离加权
│   ├── embed.go          # 向量嵌入客户端适配（支持本地 keyless Ollama）
│   └── tool.go           # search_docs 注册工具（Span 引用契约与终态分类）
├── eval/                 # 检索评测 Harness（离线受控实验与数据对账）
│   ├── run.go            # 评测协调器（成对受控参数锁定、索引预检）
│   ├── collector.go      # 运行时无截断全文证据收集器
│   ├── grader.go         # 程序化 Span 覆盖率判定器（禁 LLM-as-Judge）
│   ├── agent_grader.go   # Agent 轨迹判定：工具子序列/答案片段/禁止项（ADR-0022）
│   ├── aggregate.go      # 分布指标与 pass@1/pass^k/按 tag 聚合
│   ├── aggregate_view.go # 聚合表读取与渲染视图（体积门禁拆分）
│   ├── gate.go           # 显式 pass@1 门禁（退出码 3）
│   └── report.go         # 结构化 Markdown / JSON 报表渲染与落盘
├── prompts/              # 版本化系统提示词（go:embed 内嵌）
│   ├── prompts.go        # Get(version) 模板管理器
│   ├── default-v1.md     # 生产服务默认提示词
│   ├── eval-template-v1.md # 历史对照空提示词
│   └── eval-template-v2.md # Grounded Citation 铁律与反幻觉拒答规范
├── store/                # 任务状态存储（TaskStore & SessionStore 接口）
│   ├── store.go          # 内存原子存储（默认任务存储）
│   ├── session.go        # 内存会话与多轮消息存储
│   ├── checkpoint.go     # 内存步骤级断点与 waiting_approval 状态机（ADR-0027）
│   ├── sql.go            # modernc SQLite WAL 持久化、原子 CAS 抢占与崩溃补偿
│   ├── sql_session.go    # SQLite 会话与历史消息持久化（复合索引优化）
│   └── sql_checkpoint.go # SQLite task_checkpoints 表、审批单事务 CAS 与断点感知恢复
├── llm/                  # 模型适配层（OpenAI 兼容协议封装）
│   ├── client.go         # ChatWithTools、幂等 joinEndpoint、Usage 解析
│   ├── retry.go          # 429/5xx 指数退避与 Retry-After 解析（请求体逐次重建）
│   └── stream.go         # ChatWithToolsStream 原生 SSE 流式解析（首包前可重试、产出后禁重试）
├── metrics/              # 监控度量（Prometheus 官方客户端；任务耗时直方图 + pending 注入）
├── obs/                  # OpenTelemetry GenAI 追踪（OTLP/HTTP，零内容采集，ADR-0023）
├── config/               # 扁平配置解析器（环境变量 > config.yaml > 默认值）
├── docs/                 # ADR 决策记录、设计规格、实施计划与实测报表
├── .github/workflows/    # CI 门禁：build / vet / 架构门禁 / test -race / gofmt
└── Dockerfile            # 生产多阶段镜像构建
```

## Tech Stack

Go 1.26 · modernc.org/sqlite (纯 Go 无 CGO) · prometheus/client_golang · google/uuid (UUIDv7) · OpenTelemetry (OTLP/HTTP) · slog · Docker · DeepSeek API · 本地 Ollama (nomic-embed-text) · 以标准库为主（`net/http` / `embed` / `go/parser` / `httptest` / `crypto/subtle`）。

## License

MIT
