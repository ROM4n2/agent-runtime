# ADR-0026：MCP Server 与 Client（stdio 子集）

- 状态：Accepted
- 日期：2026-11-30
- 决策者：Hermes Agent（经用户确认“做两件，偏 agent 应用/平台”）
- 关联：ADR-0017（工具即检索）、ADR-0022（运行时治理）、ADR-0023（可观测）

## 背景

2026 年 Agent 岗位 JD 中 MCP（Model Context Protocol）已从加分项变成接入标准。
仓库此前只有 P9 规划文字，没有任何可运行实现；面试时无法证明“能把工具面接到
生态协议”。同时评测集只有 5 条任务，不足以支撑组级 pass@k 与首错分布。

## 决策

1. 在 `mcp/` 新增**标准库实现**的 MCP stdio 子集，不引入第三方 SDK：
   - `initialize` / `notifications/initialized`
   - `tools/list`
   - `tools/call`（工具执行失败返回 `result.isError=true`；未知工具返回 JSON-RPC `-32602`）
   - `ping`
   - 协议版本：`2025-06-18`
2. **Server**：`mcp.Server` 包装现有 `tool.Registry`，通过 stdin/stdout 逐行
   JSON-RPC 暴露工具。`main.go -mcp-server` 以独立进程模式运行；stdout 只允许
   协议消息，日志强制走 stderr。
3. **Client**：`mcp.Client` 启动外部 MCP Server 子进程，完成 initialize 握手与
   `tools/list` 发现，把远端工具包装成本地 `tool.Tool`；`main.go -mcp-upstream`
   在 Worker Pool `Start()` 前注入，复用既有白名单/预算/span 装饰器。
4. 传输只实现 stdio：换行分隔 JSON-RPC、UTF-8、消息内不得含换行；stderr 用于日志。
5. 评测集从 5 条扩到 25 条，覆盖单工具、无工具、禁止工具、多工具顺序、负号/小数、
   工具失败与时区；新增 nightly/manual 的真实模型 eval workflow，用
   `-eval-min-pass` 做回归门禁，密钥只走 GitHub Secret。

## 后果

- 正向：不增加依赖即可对接 Claude Desktop/Cursor/自研 MCP 客户端；外部工具与本地
  工具共享同一注册表、治理和 OTel span 语义；面试可现场演示协议握手与越权拦截。
- 负向/边界：只覆盖 tools 子集，不含 resources/prompts/sampling/HTTP SSE；客户端
  请求串行化，未做并发多路复用；工具结果只取 text content，图片/结构化内容留待后续。
- 安全：`tools/call` 仍受 `tool_allowlist`、`max_tool_calls`、`max_task_tokens` 约束；
  远端工具名与本地重名时由调用方显式决定覆盖顺序，禁止默认静默覆盖。

## 验证

- `go test ./mcp/ -count=1`：initialize/tools list/call/协议错误/工具错误/取消。
- `go test -race ./... -count=1`：全仓回归。
- `go run . -mcp-server` 用脚本发 JSON-RPC 行，stdout 只含响应。
- 真实模型 `-eval -group agent -set eval/tasks/agent_v1.json -repeat 3`，产出
  pass@1 / pass^k / 首错分布报表。

## 补记（2026-12-01，实现复核后勘误）

正文保留原决策，以下为落地事实与偏差，冲突时以本节为准：

1. **握手限时**：`mcp.HandshakeTimeout`（默认 10s）覆盖 initialize / initialized /
   tools/list 三帧。上游起得来却不回帧时，进程必须在有限时间内失败退出；此前只跟随
   主 ctx，会在观测与 HTTP 起来之前无限挂死（无日志、无健康端点）。
2. **重名处理已落地**：上文「由调用方显式决定覆盖顺序」由装配层 `registerMCPTools`
   实现为**跳过并告警**，不覆盖已注册工具——工具白名单按名字放行，覆盖内置实现
   等于绕过白名单（`main.go` + `worker.Pool.HasTool`，有冲突用例锁定）。
3. **服务端模式边界**：`-mcp-server` 只暴露 `calculate` / `current_time`（不含
   `search_docs`），且**无鉴权、无工具白名单**；「越权拦截」只在客户端注入路径成立。
   面试演示时不要把它当作安全边界。
4. **nightly 门禁的真实语义**：`Agent Eval` workflow 用 `preflight` job 探测 Secret；
   缺失时 `agent-eval` job 被 `needs`/`if` 判为 **skipped**（灰色、非通过），不再用
   `exit 0` 把「未运行」伪装成「通过」；「门禁未运行」不得当作「回归通过」。
5. **验证脚本未入库**：第 3、4 条验证依赖的 JSON-RPC 脚本没有随仓库提供，
   可按协议手写（每行一帧 JSON-RPC，UTF-8，消息内不得含换行）。

## 补记（2026-12-01，工具执行兜底与命令解析加固）

正文决策不变；以下为新增的边界约定（对应 repo-map §5 known risks ①②⑤）：

1. **工具执行兜底**：`mcp.ToolTimeout`（默认 60s）为单次 `tools/call` 加执行截止；
   `<=0` 关闭。`-mcp-server` 的服务循环改用 `signal.NotifyContext`（SIGINT/SIGTERM 可中断）。
   仅对尊重 `ctx` 的工具生效——Go 无法强杀忽略取消的工具，故服务端默认只暴露
   `calculate` / `current_time` 等快速且 ctx-aware 的工具。
2. **零值服务端**：`Server.registry()` 在 `Registry == nil`（未经 `NewServer` 构造的零值
   `Server`）时回落 `tool.DefaultRegistry()`，`tools/list` 不再空指针 panic。
3. **上游命令解析**：`-mcp-upstream` 由 `mcp.SplitCommandLine` 解析——空白分词、单/双引号
   分组并剥离、反斜杠按字面量保留（Windows 路径安全）；未闭合引号在启动期显式失败
   （退出码 2），不再用 `strings.Fields` 把含空格路径拆错。

