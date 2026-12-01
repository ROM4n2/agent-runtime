# ENGINEERING NOTES — agent-runtime

本文是 `AGENTS.md` 的详细展开：验证基线、符号地图与局部工程红线。架构层面的
「实现了什么 / 基于什么架构 / 借鉴了什么」见根级 `ARCHITECTURE.md`；规范性 Go 规则
见 `docs/GO-STANDARDS.md`；决策沿革见 `docs/adr/`。

---

## 1. 验证基线（Ground Truth）

- 主测试命令：`GOWORK=off go test -race ./... -count=1`
  - 实测（2026-12-01，HEAD e7d0824）：624 条用例结果（顶层 Test 函数 423 = 421 PASS + 2 既有
    helper skip，子测试 203 PASS）/ 14 个包，0 失败、0 data race，约 16s。
  - 数字口径：顶层 PASS/子测试 PASS 直接来自 `go test -v` 的 `--- PASS` 行计数；改动基线时同步此节。
  - 代码规模（同日 `git ls-files '*.go'`）：130 个 Go 文件 = 62 生产 / 68 测试，共 24,938 行。
  - `/run` 提交路径：`api.HandleRun`（`api/handler.go:110`）、32KB 上限（`:113`）。
- 构建 / 静态检查：`GOWORK=off go build ./...` + `GOWORK=off go vet ./...`（干净无警告）。
- 架构门禁：`GOWORK=off go test -v -run TestArchitecture . -count=1`
  （全仓 AST DAG 白名单 + 生产 ≤400 行 / 测试 ≤800 行，128 个 Go 文件全量受控）。
- 仓库门禁：`python3 scripts/check_repo_hygiene.py --all`、
  `python3 scripts/check_repo_structure.py --all`（stdlib-only，pre-commit 与 CI 同源）。
- 基准：`go test -bench=. -benchmem ./worker/ ./api/`。
- `GOWORK=off` 必须显式给出：仓库可能处于父级 `go.work` 之下，否则包解析漂移。
- 若首次运行失败，先对照本节基线排查「既有失败」，不要归因于后续改动。

---

## 2. 入口与核心符号地图

- **Entrypoint**：`main.go` → `runWithArgs(os.Args[1:])` → `parseFlags` → `config.Load("")`
  → 子命令短路（`-index` → `runIndexCmd` 建检索索引；`-eval` → `runEvalCmd` 跑对照评测）
  → 服务路径：`retrieval.Open(indexPath(conf), retrievalOptions(conf))` +
  `idx.CheckFresh`（仅告警不阻断）→ `store.NewStore()` / `store.NewSQLStore(conf.DbPath)`
  → `worker.NewPool(conf.WorkerConcurrency, taskTimeout, s, llm.NewClient(cfg))`（`main.go:204`）
  → `SetMaxQueueSize` / `SetMaxContextTokens` / `SetSessionHistoryLimit` / `SetSessionStore` /
  `RegisterTool(retrieval.SearchTool(...))` / `registerMCPTools`（`main.go:211-228`）→ `s.RecoverTasks(ctx)` 崩溃补偿（`main.go:234`）
  → `p.Start()` → 后台 `enqueueRecovered`（`EnqueueWait` 阻塞重灌 pending）
  → `api.NewHandler(s, p, conf.APIAuthKey)` → `:8080`，信号触发 30s 两阶段优雅停机
  （`os.Exit(run())`，禁用 `log.Fatal`）。
- **Data Flow**：`POST /run` → `api.HandleRun`（`api/handler.go:110`；`MaxBytesReader` 32KB
  在 `:113`）→ `store.Create` / `CreateInSession`（`:129-131`）→ `runner.Enqueue(id)`（`:138`，
  满则 503 + `Retry-After: 1` 并 `store.Delete` 补偿）→ `metrics.IncSubmitted`
  → `worker.process`（`worker/pool.go:193`）→ `inFlight.Store`（`:211`）→ `store.Update(running)`
  → `agent.RunWithOptions`（`agent/engine.go:64`，`Run` 为其薄封装，`:231`）：
  `llm.ChatWithTools` ⇄ `tool.Registry.ExecuteErr` + `RetryableError` 按 `tc.ID` 去重单次退避
  → `store.Complete(done|failed)` → `metrics.IncDone/IncFailed`
  → 客户端 `GET /tasks/{id}` 轮询或 `GET /tasks/{id}/events` SSE。

### 包职责

- `main` / `cli.go`：组合根（弹性并发池、会话存储注入、两阶段停机）；`cli.go` 承载 `-index`
  与 `-eval` 短路子命令；根级 `architecture_test.go` 承载全仓 AST DAG 与行数预算门禁。
- `api/`：`Handler{store, runner TaskRunner, authKey}`（DIP：消费者接口，禁 import `worker`，
  有静态门禁）；`handler.go` REST CRUD；`session_handler.go` 会话元数据与消息流；
  `events.go` SSE（`event: delta` 打字机增量与 `event: step` 完成帧）与写超时清理；
  `middleware.go` 中间件链；`demo.go` 内嵌 `demo.html`。
- `agent/`：纯认知内核。`engine.go` ReAct 循环（`opts.HistoryMessages` 多轮历史、
  `opts.SystemPrompt`、`opts.OnUsage` 跨步 Token 累加、`opts.OnDelta` 增量回调）；
  `compactor.go` 纯算法滑动截断（无堆分配 `EstimateTokens`、轮次原子保全 `CompactMessages`）；
  `Chatter` 接口；`trace.go` `TraceStep`/`TraceEvent`/`TraceBuffer`（有界环形，512B 安全截断，
  `SubscribeEvents` 广播）。
- `agent/tool/`：`Tool` + `RetryableError` + `TerminalClassifier`（错误终态协议下沉，
  斩断调度池反向依赖）+ `Registry`；内置 `calculate`（AST 递归下降，防注入）与 `current_time`。
- `retrieval/`：独立顶层检索包（静态门禁禁 import `agent`/`worker`/`api`）；`index.go`
  （生命周期 + `ErrCorpusStale` + `CheckFresh`）、`schema.go`（DDL 与表版本指纹）、
  `search.go`（FTS5 词法 + RRF 融合）、`vector_search.go`（vec0 KNN）、`embed.go`
  （向量客户端适配）、`chunk.go`（分块窗口）、`fingerprint.go`（语料指纹）、`tool.go`
  （`search_docs`，实现 `TerminalClassifier` 暴露 `"index missing"`）。
- `mcp/`：MCP stdio 协议子集（ADR-0026）：`protocol.go` JSON-RPC、`server.go` 本地工具暴露、
  `client.go` 外部 Server 子进程握手与 `tools/list` 发现；远端工具实现 `tool.Tool`。
- `eval/`：评测 harness（ADR-0018/0022）：`run.go` 受控参数与预检、`collector.go` 全文收集、
  `grader.go` Span 覆盖率、`agent_grader.go` 工具有序子序列/答案片段/禁止项、`aggregate.go`
  分布指标与 pass@k、`gate.go` 显式阈值、`report.go` Markdown+JSON 报表。
- `prompts/`：版本化系统提示词（`go:embed`），`default-v1`、`eval-template-v1`（空对照）、
  `eval-template-v2`（Grounded Citation 铁律）。
- `store/`：`TaskStore` / `SessionStore` 接口；`store.go` 内存任务存储；`session.go` 内存会话；
  `sql.go` SQLite WAL 任务持久化与原子 CAS 抢占；`sql_session.go` 会话与历史消息持久化；
  `RecoverTasks` 启动断电补偿。
- `worker/`：`Pool`（Push-Notify 事务性抢占并发池，`tasks.ClaimNext` 原子 CAS，零 channel 阻塞，
  零 retrieval 依赖）；`cancel.go`（抢占取消句柄）；`usage.go`（Token 计量落盘）；
  `session.go`（多轮历史组装 + 压缩 + 原子写回）；两阶段优雅停机 + 队列 503 + context 取消树。
- `llm/`：`Client`（OpenAI 兼容，幂等 `joinEndpoint` 防 `/v1/v1`，支持本地免密 Ollama，
  透传 `Temperature`/`Seed`，解析 `Usage`）；`retry.go` 429/5xx 指数退避 + `Retry-After`；
  `stream.go` 原生 SSE 解析与工具调用分块组装。
- `metrics/`：包级计数器 + Prometheus 文本导出（`agent_tasks_*` / `agent_llm_*`）；
  `agent_tasks_pending` 与 `agent_tasks_waiting_approval` 不是计数器，而是 scrape 时刻
  回调装配层注入的数据源实时取数（`Set*Source`），避免镜像计数与存储状态机漂移。
- `config/`：`Config` 14 项扁平解析（`worker_concurrency`、`max_context_tokens`、
  `session_history_limit`、`pprof_addr` 等）。
- 根级 `pprof.go`：独立端口与 mux 提供 `/debug/pprof/*`，默认关闭。

### 可复用的既有轮子

`agent.Chatter` / `llm.Embedder` 接口使测试可注入假实现；`httptest` 集成测试端到端跑
`POST /run → 轮询 → done`；`go:embed` 单页 Demo；`TraceBuffer` 同时服务轮询快照与 SSE 订阅。

---

## 3. 局部工程红线与踩坑

- **路由分两组**：业务路由 `POST /run`、`GET /tasks/{id}`、`POST /tasks/{id}/cancel`、
  `GET /tasks/{id}/events` 走全链（Recover→RequestID→Limit→Auth）；运维路由 `/healthz`、
  `/metrics`、`/` 只走 Recover→RequestID，永远不要把探活/指标塞进限流与鉴权
  （曾因此被 429 误报不健康）。
- **store 一律走方法**：map 不支持并发写，`Create/Update/Complete/Get` 整段持锁；
  `Get` 返回副本，改副本不落库。禁止外部直接读写 `s.tasks`。
- **终态只能由 `store.Complete` 写**：杜绝「done 却带 error」；失败时存粗粒度分类
  （`task timeout` / `server shutdown` / `max steps exceeded` / `index missing` /
  `upstream error` / `canceled: {reason}`），错误全文只进 slog，绝不能把上游响应体放进
  `Task.Error`（`Task` 会被原样序列化返回）。也不要在 `Task` 加内部字段。
- **`Pool.Stop` 用 `cancel()` 而非 `close(queue)`**：避免向已关闭 channel 发送 panic。
  `Enqueue` 是基于 SQLite WAL 事务队列削峰的非阻塞唤醒（默认上限 10,000，
  `Pool.SetMaxQueueSize` 注入），超限快速失败 503 + `Retry-After: 1`；未超限通过
  `wakeUp chan struct{}` 非阻塞唤醒，worker 主动 `ClaimNext` 拉单。崩溃恢复重灌才用
  `EnqueueWait`（队列满阻塞等待，停机即中止且任务保持 pending）。**装配顺序**：
  `SetMaxQueueSize` / `SetMaxContextTokens` / `SetSessionStore` / `RegisterTool` 必须在
  `p.Start()` 之前调用（`main.go:204-228`）。
- **取消语义分层**：`context.Cause` 精确归因——`userCancelCause`（reason 白名单脱敏）/
  `DeadlineExceeded`（task timeout）/ `Canceled`（server shutdown）；`process` 注册句柄必须
  先 `inFlight.Store` 再派生超时子 ctx 并更新 running（`worker/pool.go:211`），否则取消可能
  落在窗口期丢失。
- **`agent.Run` 步数上限 5**：防模型死循环；工具出错支持 `tool.RetryableError` 按 `tc.ID`
  去重重试一次（`waitBackoff` 感知 ctx），仍失败或 permanent 则写粗分类进 trace
  （`tool error: retryable|permanent`）并把错误串喂回模型自纠。ctx 取消透传到每次 LLM 与
  工具调用（per-task 超时可配，缺省 30s）。
- **检索语料与评测三关**：① `retrieval.listDocs` 仅索引 `.md` 且排除隐藏路径与
  `docs/eval/` 评测产物，防止 SQLite 二进制自索引正反馈膨胀与隐藏目录改写导致指纹永漂移；
  ② `TraceBuffer` 512B 截断会截断 `search_docs` 多条 hit JSON，评测收集器必须用包装工具
  捕获未截断全文（`GradeWithHits`）并以 `salvageHits` 兜底；③ 检索 chunk span 与答案段
  span 口径不同，评测按每条期望段覆盖率 `|want ∩ ∪got| / |want| >= 0.5` 判定而非整段 IoU。
- **SSE 必须清写截止时间**：`http.Server.WriteTimeout` 同样作用于流式响应，30s 被掐
  → handler 内 `http.NewResponseController(w).SetWriteDeadline(time.Time{})`
  （`api/events.go:63`；不支持时忽略 `ErrNotSupported`）；`TraceBuffer.Append` 对订阅通道
  select+default 非阻塞投递，慢消费者只丢自己增量，终态用快照对账补齐。
- **Trace 有界**：`DefaultMaxTraces = 1000` FIFO 驱逐防 OOM；detail 512B 截断用
  `unicode/utf8.RuneStart` 回退到字符边界，杜绝乱码。
- **SQLite 写吞吐**：`id INTEGER PRIMARY KEY AUTOINCREMENT` + `res.LastInsertId()`，
  禁止 `SELECT MAX(CAST(id AS INTEGER))`（全表扫描裹在排他写锁里，曾劣化到 <480 QPS）；
  `RecoverTasks` 全程事务。
- **config.yaml 只接受扁平子集**：合法 key 共 14 项（`deepseek_api_key`、`api_auth_key`、
  `model`、`db_path`、`task_timeout_seconds`、`max_queue_size`、`worker_concurrency`、
  `max_context_tokens`、`session_history_limit`、`pprof_addr`、`embed_base_url`、
  `embed_api_key`、`embed_model`、`embed_dim`）；嵌套/未知 key 一律启动失败不静默。
  文件不入库（含密钥），示例是 `config.yaml.example`；同名环境变量优先级更高。
- **上游重试与流式不变式**：仅对 429 与 5xx 退避重试，严禁重试 400/401/403/404/422；
  `Retry-After` 受 `MaxDelay` 封顶；流式仅首包前可重试，产出 delta 后断流坚决不重试。
- **计量与状态机解耦**：`RecordUsage` 与 `Complete` 关注点分离；失败任务亦需计量（失败调用
  同样计费）；计量落盘失败仅打日志，绝不把成功任务改写为失败。
- **会话存储与上下文防爆纪律**：`worker.process` 严禁在 `pool.go` 堆砌多轮会话代码
  （硬限 400 行），必须经 `worker/session.go` 的 `assembleSessionMessages` 驱动
  `agent.CompactMessages` 滑动窗口折半压缩；`recordSessionTurn` 必须显式处理并包装
  `AppendSessionMessage` 错误，禁止 `_ =` 静默吞错。
- **请求/响应体积护栏**：`/run` body `MaxBytesReader` 32KB；LLM 响应 `io.LimitReader` 1MB。
- **依赖纪律**：默认零第三方依赖（metrics 用 `sync/atomic` 手写 Prometheus 文本），唯一例外
  是 `modernc.org/sqlite`；引入任何新依赖前先立 ADR。
- **Git hooks**：`core.hooksPath=.githooks`。改 `.githooks/pre-commit` 后若 git 报
  `cannot spawn ... No such file or directory`，是编辑器/工具给脚本加了 UTF-8 BOM 弄坏
  shebang；用 `tail -c +4 .githooks/pre-commit > tmp && mv tmp` 去 BOM。
- **CRLF/LF**：`.gitattributes` 全局 `* text=auto eol=lf`，`.githooks/**` 与 `*.sh`
  强制 LF。Windows 工作区出现整仓「已修改」时，先用 `git ls-files --eol` 核实是
  index LF / 磁盘 CRLF 的假 diff，不要据此 mass-reformat。
- **终端编码**：Unix-like shell 直接 curl 发送非 ASCII JSON 可能因终端编码到达服务端变成
  body 解析错误——是终端的问题不是服务的问题；验证 HTTP 契约用 `httptest`/客户端库。
- **`exit 0` 不等于正确**：本仓的静默失败（假绿）靠三道自检兜底——① 双静态架构门禁
  `api/architecture_barrier_test.go`（api 禁 import worker）与
  `retrieval/architecture_test.go`（retrieval 禁 import agent/worker/api）；② 提交期密钥扫描；
  ③ 逆向突变测试（改坏实现必须确定性转红）与评测 harness 自证。
- **Windows/交叉**：路径反斜杠/正斜杠均可；`go:embed` 路径相对包目录。

---

## 4. 文档索引

- 架构总览：`ARCHITECTURE.md`（What Agent / What Architecture / What Borrowed / 权衡）。
- Go 规范：`docs/GO-STANDARDS.md`；速查：`docs/GO-CHEATSHEET.md`。
- 决策记录：`docs/adr/0001`…`0021`（0019 事务队列 + 流式、0020 会话状态机 + 压缩、
  0021 上游退避 + Token 成本 + 诊断端口）。
- 检索评测实证：`docs/eval/2026-10-25-hybrid-r3.md` 等。
- 实现计划（历史）：`docs/implementation_plan_p1.md`…`p8.md`。