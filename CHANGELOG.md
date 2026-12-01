# Changelog

本项目遵循 [Keep a Changelog](https://keepachangelog.com/zh-CN/1.1.0/) 与 [Semantic Versioning](https://semver.org/lang/zh-CN/)。完整历史见 `git log`（Conventional Commits）。

## [Unreleased]

### Added
- 步骤级 Checkpoint 与 Human-in-the-Loop 工具审批流（ADR-0027）：新增非终态 `waiting_approval`、
  `store.CheckpointStore`（内存 + SQLite `task_checkpoints`）、`tool.ApprovalClassifier` 与配置项
  `approval_required_tools`；命中高危工具时落盘断点并释放 worker 槽位，人工 `POST /tasks/{id}/approve`
  批复后从断点续跑（已执行完的工具不重跑），SSE 新增 `event: approval_required`。
- Agent 轨迹评测证据落盘：逐任务 JSON 新增原始回答（`RawAnswer`）与工具调用参数/结果（`ToolTrace`），可离线复核。
- MCP stdio Server/Client（ADR-0026），含上游握手限时与工具重名判重。
- 会话状态机、滑动上下文安全压缩与并发池弹性配置（ADR-0020）。
- OpenTelemetry GenAI 链路追踪（ADR-0023）、Prometheus 指标与 UUIDv7 任务 ID（ADR-0025）。

### Fixed
- `-mcp-upstream` 命令行改为引号感知（含空格路径不再拆错）；`-mcp-server` 工具执行增加超时兜底；零值 `mcp.Server` 在 `tools/list` 不再 panic。
- nightly `Agent Eval` 缺密钥时改为 skipped（不再假绿）。
- 上游 429/5xx 退避重试、SQLite 忙等超时等稳定性修复。

### Changed
- 仓库治理迁移 DFS v4.0，新增架构健身门禁（AST DAG + 体积预算）。
- 采用 MIT 许可。

---

> 尚未建立版本标签/发布记录；首个正式发布时于此登记版本号与日期。
