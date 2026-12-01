# Agent Runtime

[![CI](https://github.com/ROM4n2/agent-runtime/actions/workflows/ci.yml/badge.svg)](https://github.com/ROM4n2/agent-runtime/actions/workflows/ci.yml)
[![Go](https://img.shields.io/badge/Go-1.26%2B-00ADD8?logo=go&logoColor=white)](https://go.dev/)
[![License: MIT](https://img.shields.io/badge/License-MIT-yellow.svg)](./LICENSE)
[![Go Report Card](https://goreportcard.com/badge/github.com/ROM4n2/agent-runtime)](https://goreportcard.com/report/github.com/ROM4n2/agent-runtime)

异步 LLM 任务后端：客户端 `POST /run` 提交 prompt，Worker Pool 内的 ReAct 工具调用单智能体
多步执行（think → call tool → observe）后，客户端通过轮询或 SSE 取回结果。标准库优先，
opt-in 第三方依赖仅 4 个（`modernc.org/sqlite` / `prometheus/client_golang` / `google/uuid` / OpenTelemetry，见 ADR-0010 / 0023 / 0025）。

> **文档导航**：[架构总览](ARCHITECTURE.md) · [文档索引](docs/README.md) · [工程笔记](docs/ENGINEERING-NOTES.md) · [Go 规范](docs/GO-STANDARDS.md) · [ADR 决策](docs/adr/) · [贡献指南](CONTRIBUTING.md) · [安全策略](SECURITY.md) · [变更日志](CHANGELOG.md)

## 能力一览

- **异步任务 + 事务性队列**：SQLite WAL（可切内存），`worker_concurrency` 弹性并发，队列超限快速 503
- **ReAct 单智能体**：步骤上限 5，内置 `calculate` / `current_time` / `search_docs`（混合检索即工具）
- **结果双通道**：轮询 `GET /tasks/{id}` 与 SSE 打字机流 `GET /tasks/{id}/events`（`delta` / `step` / `done`）
- **HITL 人工审批**：高危工具挂起为 `waiting_approval` 并让出槽位，`POST /tasks/{id}/approve` 批复后从断点续跑（ADR-0027）
- **服务端能力**：用户取消（context 物理中断）、掉电崩溃恢复、多轮会话状态机与滑动窗口上下文压缩
- **可观测**：Prometheus 指标（`client_golang`）、可选 OTLP 链路追踪、独立 pprof 诊断端口
- **生态接入**：MCP stdio Server/Client（ADR-0026）

## 快速开始

```powershell
# 1) 配置：三选一，优先级 进程环境变量 > .env > config.yaml > 默认值
Copy-Item config.yaml.example config.yaml   # 填 deepseek_api_key / api_auth_key
# 或：Copy-Item .env.example .env；或直接设置环境变量 DEEPSEEK_API_KEY / API_AUTH_KEY

# 2) 启动（生产必须设 api_auth_key；未设默认拒绝启动，仅本地演示可 -dev）
go run .

# 3) 验证
Invoke-RestMethod -Uri http://localhost:8080/run -Method Post -ContentType 'application/json' -Body '{"prompt":"用一句话解释 goroutine"}'
Invoke-RestMethod -Uri http://localhost:8080/tasks/1
Invoke-RestMethod -Uri http://localhost:8080/healthz

# Docker
docker build -t agent-runtime .
docker run -e DEEPSEEK_API_KEY=sk-你的key -e API_AUTH_KEY=你的服务端密钥 -p 8080:8080 agent-runtime
```

全部 21 项配置键（默认值、环境变量映射与注释）见 [`config.yaml.example`](config.yaml.example)；
只接受扁平 `key: value`、未知/嵌套 key 启动失败等规则见 [ADR-0009](docs/adr/0009-configuration-loading.md)。

### CLI 子命令（运维与离线对照）

| 命令 | 用途 |
| --- | --- |
| `go run . -index docs` | 离线构建/全量重建检索索引 |
| `go run . -eval -group lexical -repeat 3` | 检索对照评测：FTS5 词法基线 |
| `go run . -eval -group hybrid -repeat 3` | 检索对照评测：FTS5 + vec0 + RRF 混合召回 |
| `go run . -eval -group agent -set eval/tasks/agent_v1.json -repeat 3` | Agent 轨迹评测（`-eval-min-pass` 可接 CI 门禁，ADR-0022） |
| `go run . -mcp-server` / `-mcp-upstream "<cmd>"` | MCP stdio 服务端 / 客户端（ADR-0026，仅限本机可信进程） |

评测集口径、成对受控参数与报表格式见 [ADR-0018](docs/adr/0018-retrieval-evaluation-harness.md)。

## API

| Method | Path | 说明 | Request Body | Response |
| --- | --- | --- | --- | --- |
| POST | `/run` | 提交任务（可选绑定会话） | `{"prompt":"...","session_id":"..."}` | `202 {"task_id":"1","session_id":"..."}`（传了才回填） |
| GET | `/tasks/{id}` | 查询状态（轮询） | - | `{"id":"1","status":"done","prompt":"...","result":"...","error":"","prompt_tokens":11,"completion_tokens":5}` |
| POST | `/tasks/{id}/cancel` | 取消在飞（`running`）任务 | `{"reason":"user_aborted"}`（可选） | `202 {"id":"1","status":"canceling"}`；不在飞（含 `waiting_approval`）返回 409 |
| POST | `/tasks/{id}/approve` | 人工审批批复（ADR-0027） | `{"call_id":"call_2","approved":true,"reason":"ok"}` | `202 {"id":"1","status":"pending"}`；非挂起态 / call_id 不匹配 409，缺 call_id 400 |
| GET | `/tasks/{id}/events` | SSE 实时流 | - | `event: delta` / `step` / `done`；挂起时 `approval_required` |
| GET | `/sessions/{id}` | 会话元数据 | - | `200 {"id":"sess_1","created_at":"...","updated_at":"..."}` |
| GET | `/sessions/{id}/messages` | 会话历史 | `?limit=N`（默认 100） | `[{"id":1,"session_id":"sess_1","role":"user","content":"...","created_at":"..."}]` |
| GET | `/healthz` | 存活探针 | - | `200 ok` |
| GET | `/metrics` | Prometheus 指标 | - | `agent_tasks_*` / `agent_llm_*` 文本格式 |
| GET | `/` | 单页 Demo | - | `text/html` |

状态机：`pending` → `running` → `done` / `failed`，另有非终态 `waiting_approval`（ADR-0027）。
命中 `approval_required_tools` 的工具调用会落盘步骤级断点、让出 worker 槽位并挂起；
`POST /tasks/{id}/approve` 批复后回到 `pending` 从断点续跑（已执行完的工具不重跑），
挂起期间 `GET /tasks/{id}` 的 `pending_approval` 给出 `call_id` / `tool` / ≤512B `arguments_preview`。
取消只作用于 `running`，对 `waiting_approval` 返回 409——放弃挂起任务统一走 `/approve`。

中间件与路由分组：业务路由走 `Recover → RequestID → 限流 → 鉴权`；`/healthz`、`/metrics`、`/` 只走 `Recover → RequestID`。
并发/队列/会话压缩/SSE 等实现细节见 [ARCHITECTURE.md](ARCHITECTURE.md)。

## 指标与不变式

`GET /metrics` 暴露任务生命周期、上游重试与 Token 成本、治理拦截计数与 `agent_task_duration_seconds` 终态直方图。
任务守恒不变式：**`submitted - done - failed = running + pending + waiting_approval`**（三个非终态互斥且穷尽，
`waiting_approval` 不占 `worker_concurrency`）。完整指标表、口径与读失败/未装配的降级语义见
[ARCHITECTURE.md §2.5](ARCHITECTURE.md)。

## 测试与门禁

```powershell
GOWORK=off go build ./...
GOWORK=off go vet ./...
GOWORK=off go test -race ./... -count=1
GOWORK=off go test . -run 'TestArchitecture_' -count=1      # AST DAG 白名单 + 行数预算
python3 scripts/check_repo_hygiene.py --all
python3 scripts/check_repo_structure.py --all
go test -bench=. -benchmem ./worker/ ./api/
```

- 架构门禁：单向依赖 DAG + 生产文件 ≤400 行 / 测试文件 ≤800 行。
- `exit 0` 不是正确性证据：关键修复必须有逆向突变测试或评测 harness 实证。

实测用例计数、基准数字、符号地图与踩坑清单见 [docs/ENGINEERING-NOTES.md](docs/ENGINEERING-NOTES.md)；
编码规范见 [docs/GO-STANDARDS.md](docs/GO-STANDARDS.md)。

## 目录结构

| 目录 | 职责 |
| --- | --- |
| `api/` | HTTP 接入：路由与中间件、SSE、审批端点、内嵌 Demo |
| `agent/` | 认知内核：ReAct 循环、断点、压缩、Trace；`agent/tool/` 为工具注册表 |
| `worker/` | 并发池、取消树、断点挂起与终态归因、Token 计量 |
| `store/` | `TaskStore` / `SessionStore` / `CheckpointStore`（内存 + SQLite 双实现） |
| `retrieval/` | FTS5 + vec0 + RRF 混合检索（`search_docs`） |
| `llm/` | OpenAI 兼容客户端、流式解析、429/5xx 退避 |
| `mcp/` `eval/` `metrics/` `obs/` `config/` `prompts/` | 协议接入、评测 harness、指标、追踪、配置、提示词 |
| `docs/` | ADR、设计规格、实施计划（`docs/plan/`）、评测证据、Go 规范 |

逐文件符号地图见 [docs/ENGINEERING-NOTES.md §2](docs/ENGINEERING-NOTES.md)。

## Demo

浏览器打开 http://localhost:8080 即可提交 prompt：页面轮询展示状态演进（`pending → running → done`），
命中审批时弹出面板（工具名 / `call_id` / 参数预览 + 三个决议按钮），点击后带 Bearer Token 调 `/approve` 继续轮询。
零依赖单页（`go:embed` 内嵌、离线可用），Token 存 `localStorage` 自动回填。

## 评测证据

检索对照（ADR-0018）与 Agent 轨迹（ADR-0022）的完整报表、逐题明细与复跑口径见 [docs/eval/](docs/eval/)；
索引式导航见 [docs/README.md](docs/README.md)。

## Tech Stack

Go 1.26 · modernc.org/sqlite（纯 Go 无 CGO） · prometheus/client_golang · google/uuid · OpenTelemetry(OTLP/HTTP) · slog · Docker
（其余为标准库：`net/http` / `embed` / `go/parser` / `httptest` / `crypto/subtle`）

## License

MIT
