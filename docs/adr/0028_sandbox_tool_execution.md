# ADR-0028：高危工具安全沙箱（Docker 隔离与凭证隔离）

- **日期**：2026-12-01
- **状态**：提议中（P14 里程碑）
- **上游依赖**：ADR-0008（Agent 工具循环）、ADR-0013（分层与依赖倒置）、ADR-0022（运行时治理）、ADR-0024（安全基线）、ADR-0027（步骤级 Checkpoint 与 HITL 审批流）
- **下游影响**：`sandbox/`（新建顶层包）、`architecture_test.go`（注册 `agent-runtime/sandbox` 白名单）、`config/sandbox.go`、`main.go`（或根包 `wire_sandbox.go` 防 400 行超限）、`metrics/metrics.go`
- **上位规范**：`AGENTS.md`（零新增第三方依赖、单向 DAG 白名单、生产文件 ≤400 行、测试文件 ≤800 行、`exit 0` 不是正确性证据）

---

## 背景与痛点

P13 落地了步骤级 Checkpoint 与 HITL 人工审批流，但仓库现有内置工具（`calculate`、`current_time`、`search_docs`）均为纯只读/无副作用工具，尚无真正需要隔离执行的高危能力。面向 2026 企业级 Agent Runtime 需求，存在两处核心缺口：

1. **“脑手未分离”（Brain-Hands Split 缺失）**：Agent 进程本身持有 `DEEPSEEK_API_KEY`、`API_AUTH_KEY` 与 SQLite 数据库文件访问权限。若直接在宿主机进程内执行模型生成的代码或命令（如 `os/exec` 跑 `python3` / `sh`），一旦发生提示注入或越权代码，模型可直接读取 `os.Environ()` 窃取密钥或破坏数据库。
2. **资源与输出无硬隔离**：无界执行的子进程可能死循环打满 CPU、分配大量内存触发宿主机 OOM、发起外网 SSRF 请求，或打印数 MB 垃圾输出直接撑爆 LLM Context Window。

因此，本 ADR 引入独立顶层包 `sandbox/`，基于标准库 `os/exec` 调用 Docker CLI（**零新增第三方依赖**），落地一个默认关闭、显式开启、且**默认实现 `tool.ApprovalClassifier`（强制联动 P13 HITL 审批）**的受限代码执行工具 `run_python`。

---

## 决策

### 决策 1：独立顶层包 `sandbox/`，保持与 `mcp/`、`retrieval/` 同等分层地位

- 新建 `sandbox/` 包，在 `architecture_test.go` 注册白名单：
  - `"agent-runtime/sandbox": {"agent-runtime/agent/tool", "agent-runtime/llm"}`
  - 根包 `"agent-runtime"` 允许 import `"agent-runtime/sandbox"`
- `worker`、`agent`、`api`、`store` **均不直接 import `sandbox`**，继续严守 Clean Architecture 单向 DAG。

### 决策 2：基于 Docker CLI 的硬隔离策略（Fail-Closed，零第三方 SDK）

抽象 `sandbox.Executor` 接口，提供 `DockerExecutor` 实现（通过 `exec.CommandContext` 调用 `docker run`，不引入重型 Docker Go SDK）：

每次工具调用启动一个一次性容器，强制注入以下安全参数（硬编码不可被工具参数覆盖）：

- `--rm`：执行完毕自动清理容器，防止容器泄漏；
- `--network=none`：彻底断网，杜绝 SSRF 与数据外泄；
- `--read-only` + `--tmpfs /tmp:rw,noexec,nosuid,size=64m`：只读根文件系统 + 受限内存临时盘；
- `--cap-drop=ALL` + `--security-opt=no-new-privileges`：移除全部 Linux Capabilities 并禁止提权；
- `--user=65534:65534`（nobody）：强制非 root 运行；
- `--memory=<limit>`（默认 `128m`）、`--cpus=<limit>`（默认 `0.5`）、`--pids-limit=64`：防 OOM / CPU 饿死 / Fork Bomb；
- `--name=ar-sbx-<uuid>`：绑定唯一容器名；当 `ctx` 超时或用户触发 `POST /tasks/{id}/cancel` 时，除终止 `exec.CommandContext` 子进程外，**显式执行 `docker rm -f <name>`** 防止孤儿容器在后台继续空转。

### 决策 3：严格凭证隔离与输出字节截断

1. **零宿主机环境变量透传**：`exec.Cmd.Env` 仅传递最小安全白名单（如 `PATH`、`DOCKER_HOST` 供本机 CLI 连接 daemon），绝不把 `DEEPSEEK_API_KEY`、`API_AUTH_KEY`、`EMBED_API_KEY` 传给容器，且绝不在 `docker run` 中使用 `-e` 透传宿主机变量。
2. **受限输出缓冲（`limitedBuffer`）**：`stdout` 与 `stderr` 各自限制最大采集字节（默认 `8192` 字节，超出截断并附带 `\n[output truncated]` 标记），防止恶意代码打印海量日志撑爆内存与 LLM 上下文。

### 决策 4：与 P13 HITL 审批流默认联动 + 默认关闭（Fail-Closed）

- 新增配置项（扁平 key，放于 `config/sandbox.go` 防 `config/config.go` 超 400 行）：
  - `sandbox_enabled`（`SANDBOX_ENABLED`，默认 `false`——未显式开启时不注册 `run_python` 工具）
  - `sandbox_image`（`SANDBOX_IMAGE`，默认 `python:3.12-alpine`）
  - `sandbox_timeout_seconds`（`SANDBOX_TIMEOUT_SECONDS`，默认 `10`）
  - `sandbox_memory_mb`（`SANDBOX_MEMORY_MB`，默认 `128`）
  - `sandbox_require_approval`（`SANDBOX_REQUIRE_APPROVAL`，默认 `true`）
- `sandbox.PythonTool` 实现 `tool.Tool` 与 `tool.ApprovalClassifier`：
  - 默认 `RequiresApproval() == true`，触发 P13 `waiting_approval` 挂起与人工审阅代码片段；
  - 批准后在隔离容器内执行并返回结构化 JSON（`exit_code`、`stdout`、`stderr`、`timed_out`、`truncated`）。
- 区分系统故障与代码报错：
  - 用户代码语法错 / 非零退出码：属于正常工具观测结果，压成可读结果喂回模型自纠（`Errors-As-Messages`）；
  - Docker daemon 不可达 / 镜像拉取失败：返回实现 `tool.TerminalClassifier` 的脱敏错误（如 `"sandbox unavailable"`），避免模型反复空转重试。

### 决策 5：可观测性与防膨胀拆分

- `metrics/metrics.go` 新增 `agent_sandbox_runs_total`（按 `outcome` 标签：`ok` / `nonzero` / `timeout` / `error`）与 `agent_sandbox_duration_seconds` 直方图。
- 由于 `config/config.go`（384 行）与 `main.go`（388 行）已逼近 400 行门禁，配置解析拆分到 `config/sandbox.go`，主程序装配拆分到根包 `sandbox_wire.go`，确保全仓无文件突破 400 行红线。

---

## 被否决的方案

| 方案 | 否决理由 |
| --- | --- |
| 直接宿主机 `exec.Command("python3", ...)` | 无文件系统/网络/PID 隔离，模型代码可直接读 `DEEPSEEK_API_KEY` 与 SQLite 文件，安全风险不可接受 |
| 引入 `github.com/docker/docker/client` SDK | 传递依赖庞大，违背本仓零不必要第三方依赖原则；CLI 参数完全可控且测试易于通过 `CommandRunner` 接口注入 mock |
| 使用 Firecracker / gVisor 直接编排 | 需要特定 Linux 内核/KVM 权限，破坏 Windows/macOS 本地开箱演示能力；通过 `Executor` 接口预留未来替换为 Firecracker/E2B 的扩展点 |

---

## 后果

- **正向**：
  - 补齐“高危工具触发 HITL 审批 → 批准后进 Docker 沙箱隔离执行”的企业级 Agent Runtime 完整闭环。
  - 单测完全通过注入 mock runner 脱离真实 Docker daemon 运行，CI 零环境阻塞；同时提供 build tag 或环境变量门控的真实 Docker 集成测试验证隔离红线。
- **负向 / 边界**：
  - 启用 `sandbox_enabled=true` 时宿主机需安装并运行 Docker daemon 且预先存在目标镜像。
  - 冷启动容器约带来 200–500ms 延迟（可通过后续容器池预热优化，不在本期）。

---

## 验证

- 单测（无 Docker 环境全绿）：`GOWORK=off go test -race ./sandbox/... ./config/... ./metrics/... -count=1`
  - 断言 `docker run` 参数必含 `--rm`、`--network=none`、`--read-only`、`--cap-drop=ALL`、`--security-opt=no-new-privileges`、`--pids-limit`、`--user`；
  - 断言 `cmd.Env` 不含 `DEEPSEEK_API_KEY` / `API_AUTH_KEY`；
  - 断言超时/取消时触发 `docker rm -f <container_name>`；
  - 断言 `limitedBuffer` 严格截断并标记 `truncated=true`；
  - 断言 `PythonTool` 与 P13 审批流端到端联动（未批准不调用 `Executor`，批准后才执行）。
- 真实 Docker 集成验证（本机有 Docker 时运行 `SANDBOX_DOCKER_TEST=1`）：
  - 验证容器内读取宿主机环境变量拿不到密钥；
  - 验证容器内写 `/` 报只读文件系统错；
  - 验证容器内联网失败（`--network=none`）；
  - 验证死循环超时后容器被强杀清理（`docker ps -a` 无残留）。
- 架构与仓库门禁全绿：`GOWORK=off go test . -run 'TestArchitecture_' -count=1`、`python3 scripts/check_repo_hygiene.py --all`、`python3 scripts/check_repo_structure.py --all`。
