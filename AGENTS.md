# Project Guidelines

agent-runtime 是一个 Go 异步任务后端服务：客户端 `POST /run` 提交 prompt，服务落库入队，
Worker Pool 内的 ReAct 工具调用智能体（DeepSeek，OpenAI 兼容协议）多步执行后，由客户端
轮询或 SSE 取回结果。标准库优先；opt-in 第三方依赖仅有 `modernc.org/sqlite`、OpenTelemetry、`prometheus/client_golang` 与 `google/uuid`（ADR-0010 / ADR-0023 / ADR-0025）。

## 验证基线（提交前必须全绿）

- 构建：`GOWORK=off go build ./...`
- 静态检查：`GOWORK=off go vet ./...`
- 全量测试：`GOWORK=off go test -race ./... -count=1`
- 架构门禁：`GOWORK=off go test . -run 'TestArchitecture_' -count=1`
  （全仓 import 白名单 + 生产文件 ≤400 行 / 测试文件 ≤800 行）
- 仓库门禁：`python3 scripts/check_repo_hygiene.py --all` 与
  `python3 scripts/check_repo_structure.py --all`
- 基准：`go test -bench=. -benchmem ./worker/ ./api/`
- 必须显式 `GOWORK=off`：仓库可能位于父级 `go.work` 之下，否则包解析漂移。

## 架构不变量

- 单向依赖 DAG：`api` 只依赖消费者接口 `TaskRunner`，禁止 import `worker`；
  `retrieval` 禁止 import `agent`/`worker`/`api`；由 `architecture_test.go` 静态强制。
- 默认零第三方依赖；引入任何新依赖前先立 ADR（现有例外：`modernc.org/sqlite`、OpenTelemetry、`prometheus/client_golang`、`google/uuid`，见 ADR-0010 / ADR-0023 / ADR-0025）。
- 任务终态只能由 `store.Complete` 写；失败只存粗粒度分类，错误全文进日志，
  绝不进入会被序列化返回给调用方的 `Task`。
- `store` 只经方法访问（整段持锁），`Get` 返回副本；禁止外部直接读写内部 map。
- `Pool.Stop` 用 `cancel()`，禁止 `close(queue)`；`Set*` 与 `RegisterTool` 必须在
  `p.Start()` 之前完成。
- 取消语义用 `context.Cause` 分类；`process` 必须先 `inFlight.Store` 再置 running（TOCTOU）。
- ReAct 循环步数上限 5；上游仅对 429/5xx 退避重试；流式仅首包前可重试。
- SSE handler 必须清除 `WriteTimeout` 写截止时间，否则 30s 被掐断。
- 业务路由走完整中间件链；`/healthz`、`/metrics`、`/` 只走 Recover→RequestID，
  禁止限流与鉴权。
- 配置只接受扁平 key 子集，未知/嵌套 key 启动失败；`config.yaml` 含密钥不入库，
  示例见 `config.yaml.example`。
- `exit 0` 不是正确性证据：关键缺陷修复必须有逆向突变测试或评测 harness 实证。

## 工程约定

- Conventional Commits，按 `docs` / `feat` / `fix` / `test` / `chore` 拆分；未获明确授权不 push。
- 代码注释用中文，解释「为什么」而非「是什么」。
- 行尾契约：`.githooks/**` 与 `*.sh` 固定 LF（见 `.gitattributes`）；出现整仓「已修改」
  先用 `git ls-files --eol` 判别假 diff，禁止盲目 mass-reformat。
- 详细符号地图与踩坑清单见 `docs/ENGINEERING-NOTES.md`；架构总览 `ARCHITECTURE.md`；
  Go 规范 `docs/GO-STANDARDS.md`；决策记录 `docs/adr/`。