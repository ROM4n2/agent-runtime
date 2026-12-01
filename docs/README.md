# 文档索引（Documentation Index）

本目录收录 agent-runtime 的架构决策、工程规范、设计规格与评测证据。根目录 [README.md](../README.md) 是项目主页；本页是全部文档的导航。

## 架构与规范

| 文档 | 说明 |
| --- | --- |
| [ARCHITECTURE.md](../ARCHITECTURE.md) | 系统架构总览与关键不变量 |
| [AGENTS.md](../AGENTS.md) | 仓库治理与工程红线（唯一 tracked 规则锚点） |
| [GO-STANDARDS.md](GO-STANDARDS.md) | Go 编码规范 |
| [GO-CHEATSHEET.md](GO-CHEATSHEET.md) | Go 常用写法速查 |
| [ENGINEERING-NOTES.md](ENGINEERING-NOTES.md) | 符号地图、验证基线与踩坑清单 |

## 架构决策记录（ADR）

> 决策一经采纳即冻结；修订以「补记」追加，不改正文（见各 ADR 末尾）。

| 编号 | 决策 |
| --- | --- |
| ADR-0001 | [Agent API 服务合并为阶段 2+3 主线项目](adr/0001-agent-project-as-phase-2-3.md) |
| ADR-0002 | [异步任务 + Worker Pool 架构](adr/0002-async-task-worker-pool-architecture.md) |
| ADR-0003 | [安全红线、内存存储取舍与停机/背压设计](adr/0003-security-resilience-design.md) |
| ADR-0004 | [不引入数据库 / 消息队列（持久化取舍）](adr/0004-no-persistence-no-message-queue.md) |
| ADR-0005 | [任务结果获取 —— 轮询 vs 服务端推送](adr/0005-polling-vs-server-push.md) |
| ADR-0006 | [Worker 并发上限（硬编码 3 vs 可配置）](adr/0006-worker-concurrency-count.md) |
| ADR-0007 | [项目简历定位与优化路线](adr/0007-resume-positioning-and-optimization.md) |
| ADR-0008 | [Agent 工具调用循环（消除命名错位）](adr/0008-agent-tool-calling-loop.md) |
| ADR-0009 | [配置加载方式（环境变量 vs 配置文件）](adr/0009-configuration-loading.md) |
| ADR-0010 | [引入 SQLite 持久化（opt-in）](adr/0010-persistence-sqlite.md) |
| ADR-0011 | [任务超时可配置化与优雅停机取消树](adr/0011-task-timeout-and-graceful-shutdown.md) |
| ADR-0012 | [拒绝全量 SSE，采「观测与传输解耦」窄口径 Trace](adr/0012-next-step-observation-transport-decoupling.md) |
| ADR-0013 | [领域架构正名与分层解耦（agent 内核 / 工具插件 / API 依赖倒置）](adr/0013-decouple-agent-kernel-and-dependency-inversion.md) |
| ADR-0014 | [用户主动取消与因果精准可观测](adr/0014-user-initiated-task-cancellation.md) |
| ADR-0015 | [状态机幂等与掉电崩溃恢复](adr/0015-crash-recovery-and-task-rehydration.md) |
| ADR-0016 | [实时可观测与 SSE 事件流](adr/0016-sse-task-progress-stream.md) |
| ADR-0017 | [检索能力以工具形式接入（Hybrid Retrieval as a Tool）](adr/0017-retrieval-as-tool.md) |
| ADR-0018 | [检索能力评测 harness（任务集、指标与验收口径）](adr/0018-retrieval-evaluation-harness.md) |
| ADR-0019 | [事务性持久化任务队列与 SSE 实时流式推断](adr/0019-transactional-task-queue-and-streaming-inference.md) |
| ADR-0020 | [会话状态机、滑动上下文安全压缩与并发池弹性配置](adr/0020-session-state-machine-and-context-compaction.md) |
| ADR-0021 | [上游限流退避重试、Token 成本可观测与诊断端口](adr/0021-upstream-retry-and-token-cost-observability.md) |
| ADR-0022 | [Agent 轨迹评测与运行时治理（预算、工具白名单、审计）](adr/0022-agent-trajectory-eval-and-runtime-governance.md) |
| ADR-0023 | [OpenTelemetry GenAI 链路追踪](adr/0023-opentelemetry-genai-tracing.md) |
| ADR-0024 | [安全基线（常量时间鉴权、fail-closed、限流桶）](adr/0024-security-baseline-auth-and-limiter.md) |
| ADR-0025 | [Prometheus 官方客户端与 UUIDv7 任务 ID](adr/0025-prometheus-client-and-uuidv7.md) |
| ADR-0026 | [MCP Server 与 Client（stdio 子集）](adr/0026-mcp-server-and-client.md) |
| ADR-0027 | [步骤级 Checkpoint 与 HITL 工具审批流（waiting_approval）](adr/0027-checkpoint-and-hitl-approval.md) |
| ADR-0028 | [高危工具 Docker 沙箱与凭证隔离（P14，待实施）](adr/0028_sandbox_tool_execution.md) |

## 设计规格与实现计划

- 设计规格：[`docs/specs/`](specs/)（P6 生产对齐与混合评测、P7 事务队列与流式推断、P8 会话状态机与上下文压缩）
- 实施计划：[`docs/plan/`](plan/)（P1–P14 分阶段计划，历史归档；P13 已交付，P14 待实施）

## 评测证据（`docs/eval/`）

- 检索对照（ADR-0018）：baseline / lexical / hybrid 的 `*-r3.{md,json}`
- Agent 轨迹（ADR-0022）：`2026-11-30-agent*`（含 postfix、agent25）
- 复跑与阈值口径见各报表「环境」节；结论段由人工判定。

## 演练与面试素材

- [`docs/interview/`](interview/)：项目问答、3 分钟 pitch、面试答案
- [`docs/grill/`](grill/)：ADR 压力测试记录

## 维护约定

- 文档随代码同仓演进，PR 中一并更新；ADR 只增「补记」不篡改正文。
- 本索引在新增 ADR/规格后需同步补充一行。
