# ADR-0023：OpenTelemetry GenAI 链路追踪（官方 SDK）

- **日期**：2026-11-30
- **状态**：已实施（P11 里程碑）
- **上游依赖**：ADR-0004（YAGNI 有界失败论）、ADR-0013（分层与依赖倒置）、ADR-0021（指标、Token 成本与诊断端口）
- **下游影响**：`obs/` 新包、`go.mod` 新增 OTel 依赖、`worker.Pool` 任务 span、`main.go` 装配、`config` 三个新键、`api` 外层 HTTP 中间件
- **上位规范**：`AGENTS.md`（默认零第三方依赖；引入新依赖前先立 ADR）

---

## 背景与痛点

ADR-0021 之后，运行时有 Prometheus 计数、任务级 token 字段、pprof 与步骤级 `TraceBuffer`。但三件事仍然做不到：

1. **一次任务内部的耗时分布不可见**：只能看到「这次任务 8.2s」，不知道是 LLM 慢、工具慢还是排队慢；`TraceBuffer` 只存步骤文本，没有 span 级起止时间与父子关系。
2. **跨进程/跨服务无法关联**：`X-Request-ID` 是本进程自增计数，不是 W3C Trace Context；接入网关、评测服务或前端监控时无法把同一条链路拼起来。
3. **没有标准导出**：指标只有聚合计数，无法把「某次失败任务的完整调用树」交给 Jaeger、Tempo、Langfuse、Phoenix 等现成后端分析。

这三条正是「可观测」在面试与生产中的实际含义：不是再打一条日志，而是**能用一条 trace 解释一次失败**。

---

## 决策

### 决策 1：采用官方 OpenTelemetry Go SDK，放弃手写 OTLP

新增直接依赖：

- `go.opentelemetry.io/otel`（API）
- `go.opentelemetry.io/otel/sdk`（TracerProvider、BatchSpanProcessor）
- `go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp`（OTLP/HTTP 导出）

这是 `modernc.org/sqlite` 之后的**第二个**第三方依赖例外，理由：

- OTLP 是标准线协议，手写 exporter 需要维护 protobuf/JSON 映射、重试、批量、背压与版本兼容；这部分是基础设施，不是本项目要展示的差异化能力。
- 官方 SDK 让 trace 能被任何 OTLP 后端直接消费，面试官不需要相信「自研协议也能用」。
- SDK 的异步 BatchSpanProcessor 天然满足「导出失败不能拖垮业务」这条硬约束。

**被否决**：自研 OTLP/HTTP JSON exporter。它能证明「会写协议」，但会被合理质疑维护成本与标准覆盖度；本项目的定位是运行时可靠性，不是可观测性 SDK。

### 决策 2：span 模型与 GenAI 语义约定

| span 名 | 层级 | 关键属性 |
|---|---|---|
| `invoke_agent` | 每任务根 span | `gen_ai.operation.name=invoke_agent`、`gen_ai.agent.name=agent-runtime`、`gen_ai.request.model`、`task.id`、`session.id_hash` |
| `chat` | 每步 LLM 调用 | `gen_ai.operation.name=chat`、`gen_ai.system=deepseek`、`gen_ai.request.model`、`gen_ai.usage.input_tokens`、`gen_ai.usage.output_tokens`、`gen_ai.response.finish_reasons`（成功/错误分类） |
| `execute_tool` | 每次工具执行 | `gen_ai.operation.name=execute_tool`、`gen_ai.tool.name`、`tool.call_id` |
| `http.server` | HTTP 入口 | `http.request.method`、`http.route`、`http.response.status_code` |

属性名参照 OTel GenAI semantic conventions，但**其 GenAI 部分仍是 Development/Experimental，不是稳定标准**：键名可能随 semconv 版本变化。因此不引入 `semconv` 包，键值以常量集中定义在 `obs/attrs.go`，升级时单点替换；对外只承诺「按当前快照输出」，不承诺跨版本稳定。HTTP 侧 `http.route` 使用归一化路由（`/tasks/{id}/events`），避免任务 ID 造成高基数序列。

### 决策 3：零内容采集与脱敏红线

- **绝不记录** prompt、completion、工具参数、工具返回、上游错误响应体。
- 允许记录：长度（`gen_ai.prompt.length` / `gen_ai.completion.length`）、token 数、模型名、工具名、错误粗分类、任务 ID。
- `session.id` 经 SHA-256 取前 12 位十六进制后记录；原始 session id 可能由调用方塞入业务标识（ADR-0021 的「错误全文只进日志」同一威胁模型）。
- 错误只记 `error.type`（如 `upstream_error` / `budget_exceeded` / `tool_not_allowed`），不记 `error.message` 原文。

### 决策 4：传播边界与已知识别限制

- HTTP 入口用 W3C `traceparent` 提取父上下文；响应不注入（本服务不是被调链路的根）。
- **异步队列边界不传播 trace context**：任务在 `POST /run` 时落库，worker 可能在另一个 goroutine/进程执行；当前 `store.Task` 没有 `traceparent` 字段，因此任务 span 是新 trace 的根。这是明确记录的限制，而不是假装链路连续。
- 未来若需要连续链路：在 `tasks` 表增加 `traceparent` 列，`POST /run` 写入、`worker` 读取 `trace.ContextWithRemoteSpanContext` 续接；需要 schema 迁移，单独立 ADR。

### 决策 5：配置与默认关闭

| 配置键 | 环境变量 | 默认 | 语义 |
|---|---|---|---|
| `otel_endpoint` | `OTEL_ENDPOINT` | 空 | OTLP/HTTP 端点（如 `http://127.0.0.1:4318`）；空 = 完全关闭 |
| `otel_service_name` | `OTEL_SERVICE_NAME` | `agent-runtime` | `service.name` 资源属性 |
| `otel_sample_ratio` | `OTEL_SAMPLE_RATIO` | 1.0 | 根 span 采样率，`ParentBased(TraceIDRatioBased)` |

- 端点为空时返回 noop shutdown，不构造 provider，不引入任何后台 goroutine。
- 采样率必须在 `[0,1]`，非法值启动失败（不静默夹取）。
- 关闭时 `obs` 的所有装饰器退化为直接调用内层，零额外分配。

### 决策 6：导出失败隔离

- BatchSpanProcessor 默认 5s 批量间隔；`Shutdown` 给 5s 超时并 flush。
- 导出失败由 SDK 内部记录，**绝不**向业务返回错误；任务成功与否只由 Agent 执行结果决定。
- 启动时 `otlptracehttp.New` 失败（非法端点）→ 启动失败，不静默降级为 noop——配置错误必须暴露。

---

## 被否决的方案

| 方案 | 否决理由 |
|---|---|
| 自研 OTLP/HTTP JSON exporter | 维护成本与标准覆盖度不可接受；本项目差异化不在这里 |
| 引入 `otelhttp` / `otelgrpc` | 只多一个手动中间件（~60 行）就能覆盖 3 条业务路由，没必要扩大依赖 |
| 用 OTel Metrics 替换现有 `metrics` 包 | 现有 Prometheus 文本零依赖且已被 CI/看板消费，迁移无收益 |
| 在 `agent` 包内直接 import otel | 认知内核应保持协议无关；用 `obs` 装饰器 + `RunOptions` 回调做依赖倒置 |
| 记录 prompt/completion 原文（多数 demo 的做法） | 直接违反零 PII 红线；LLM 输入常含用户业务数据 |

---

## 后果

**正向**
- 一条 trace 能回答「这次任务的时间花在哪、哪一步失败、工具调用几次」，并可直接导入 Jaeger/Tempo/Langfuse。
- HTTP 入口支持 `traceparent`，可与网关/前端链路拼接。
- 依赖面受控：只增加 OTel 三个模块，不引入 collector、gRPC 或指标 SDK。

**负向 / 代价**
- `go.mod` 新增依赖树（OTel API/SDK + `go-logr/logr` 等），供应链面扩大；由 ADR 记录并由 `go.sum` 锁定。
- 异步边界链路不连续（已记录限制）。
- 采样率默认 1.0 适合演示，生产需按流量下调，否则导出量随 QPS 线性上涨。

---

## 验证口径

- `obs/*_test.go` 用 `sdk/trace/tracetest` 断言：`invoke_agent → chat → execute_tool` 的父子关系、属性键值、错误分类；断言 payload 中不含 prompt/答案/工具参数原文。
- 用一个 `httptest` 假 OTLP 端点断言导出路径 `/v1/traces`、请求体非空、`Content-Type` 正确；端点不可达时任务仍成功（导出失败隔离）。
- `worker` 集成测试：假 chatter + 假工具跑一次任务，断言 span 树完整、`gen_ai.usage.*` 与任务 token 字段一致。
- 配置：三个新键的文件/环境变量/非法采样率三态。
- 架构门禁：`obs` 的 import 白名单登记；`agent`/`llm` 仍不 import otel。
