# ADR-0025：Prometheus 官方客户端与 UUIDv7 任务 ID

- **日期**：2026-11-30
- **状态**：已实施（P12 依赖与标识升级）
- **上游依赖**：ADR-0004（零依赖/标准库优先）、ADR-0010（modernc SQLite）、ADR-0022（治理指标）
- **下游影响**：`metrics/`、`store/`（内存与 SQLite 双实现）、`worker/pool.go`
- **上位规范**：`AGENTS.md`（引入新依赖必须先立 ADR）

---

## 背景

P0/P1 之后仓库仍有两处“自造轮子”在承担标准协议/标识职责：

1. **Prometheus 文本格式手写**：`metrics` 包用 `sync/atomic + fmt` 拼 `# HELP/# TYPE`，只有 counter/gauge，没有 histogram、labels、OpenMetrics 兼容性。对“可观测”作为卖点的项目，这等于把标准协议实现当成练习。
2. **任务 ID 为自增整数**：内存实现 `nextID++`，SQLite 实现 `INTEGER PRIMARY KEY AUTOINCREMENT`。顺序 ID 可枚举（IDOR 面），且迁移到多实例后不能做时间有序的分布式 ID。

---

## 决策

### 决策 1：采用 `prometheus/client_golang`（v1.25.0）

- 用 `prometheus.NewRegistry()` 自建注册表，避免默认注册表混入 Go/process collector。
- 现有指标名**保持不变**（`agent_tasks_*` / `agent_llm_*` / `agent_governance_*`），避免破坏已有看板。
- 新增 `agent_task_duration_seconds` 直方图，标签 `status`（`done`/`failed`），在 `worker.process` 的 defer 中按真实终态观测。
- pending 积压用自定义 `Collector`：未注入 source 时不输出该指标；source 报错时输出 `-1`（未知），保持原契约。
- `Handler()` 返回 `promhttp.HandlerFor(registry, ...)`；只输出聚合指标，零任务内容。

### 决策 2：任务 ID 改为 UUIDv7

- `store.newTaskID()` 用 `google/uuid` 的 `NewV7()`；生成失败返回空串，由调用方转为提交失败，不静默降级。
- 内存实现：删除 `nextID`，`CreateInSession` 直接生成 UUIDv7。
- SQLite 实现：
  - 新库 `id TEXT PRIMARY KEY`；
  - 旧库（`id INTEGER PRIMARY KEY AUTOINCREMENT`）启动时在单事务内重建表：`tasks_uuid` → `CAST(id AS TEXT)` 拷贝 → `DROP` → `RENAME`；
  - `ClaimNext`/`RecoverTasks` 继续 `ORDER BY id ASC`：UUIDv7 前 48 位是毫秒时间戳，字符串字典序即时间序。
- 会话消息 ID（`session_messages.id`）保持自增：它是内部排序键，不对外暴露。

---

## 被否决的方案

| 方案 | 否决理由 |
|---|---|
| 继续手写 histogram/labels | 文本格式细节多（bucket/le/escaping），自写等于重复实现标准协议 |
| 用 OTel metrics 替代 Prometheus 端点 | 现有部署按 Prometheus 抓取；两套指标源会分裂真相 |
| 保留整数 ID，仅加 `public_id` 列 | 双 ID 映射会污染所有 store 方法；重建表一次迁移更彻底 |
| UUIDv4 | 无时间序，`ORDER BY id` 丢 FIFO；v7 同时解决可排序与不可枚举 |
| 用 ULID 第三方库 | UUIDv7 已是 RFC 9562 标准，`google/uuid` 已在依赖图，无需再引入 |
| 迁移时保留旧整数序 | 旧 ID 转字符串后与 v7 字符串混排会破坏 FIFO；迁移只在启动时发生一次，接受旧任务排序靠后 |

---

## 后果

**正向**
- `/metrics` 具备 histogram/labels 与标准 exposition，可直接接 Prometheus/Grafana。
- 任务 ID 不可枚举、时间有序，SQLite 与内存实现语义一致。
- 旧库自动迁移，不需要手工 SQL。

**负向 / 代价**
- 依赖树新增 `client_golang`（含 `perks`/`procfs` 等间接依赖）与 `google/uuid` 直接依赖。
- UUIDv7 同一毫秒内的随机位不保证严格序：FIFO 只跨毫秒可断言；同毫秒并发提交的先后不构成契约。
- 旧库迁移会重写 `tasks` 表；迁移期间进程尚未开始服务，失败则整体回滚。
- 任务 ID 从短数字变为 36 字符，URL/日志体积略增。

---

## 验证口径

- `metrics`：计数器单调、治理计数可见、pending gauge 的三态（有值/无 source 省略/报错 -1）、`agent_task_duration_seconds` 直方图与 `status` 标签。
- `store`：UUID 可解析且 version=7、删除后不重用；SQLite 旧库迁移后旧行仍可按 `"1"` 读取；内存/SQLite FIFO 跨毫秒断言。
- 全量：`go test -race ./...` 全绿；`go vet`、仓库 hygiene/structure 门禁通过。
