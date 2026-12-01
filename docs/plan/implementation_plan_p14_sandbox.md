# Implementation Plan: P14 Sandboxed Tool Execution (`run_python` + Docker Isolation + HITL)

**Branch**: `feat/p14-sandbox-tool` (isolated from `master`, after P13 merged)  
**ADR Reference**: `docs/adr/0028-sandbox-tool-execution.md`  
**Repo Invariants Anchor**: `AGENTS.md` (all Go commands with `GOWORK=off`, strict line budget `<= 400` prod / `<= 800` test lines, zero new third-party dependencies, Chinese comments explaining "why")

---

## 一键交给本地 Agent 的总控提示词（直接复制使用）

> 请先将 P13 合并回 `master`，把 `0028-sandbox-tool-execution.md` 放到 `docs/adr/`，把本文件放到 `docs/implementation_plan_p14_sandbox.md`，然后把下面整段提示词发给本地 Coding Agent：

```text
请严格阅读 ./AGENTS.md、./architecture_test.go、./docs/adr/0028-sandbox-tool-execution.md 与 ./docs/implementation_plan_p14_sandbox.md，按计划分步完成 P14（高危工具 Docker 安全沙箱与凭证隔离，并与 P13 HITL 审批流联动）。

硬性红线（每完成一个 Task 必须自检）：
1. 所有 go 命令必须带 `GOWORK=off`；严禁引入任何新的第三方依赖（`go.mod` / `go.sum` 零改动）。
2. 严守 `architecture_test.go`：
   - 仅允许在 `allowedInternalImports` 中新增 `"agent-runtime/sandbox": {"agent-runtime/agent/tool", "agent-runtime/llm"}`，并在根包 `"agent-runtime"` 白名单中追加 `"agent-runtime/sandbox"`；严禁修改其他包的依赖白名单（`worker`/`agent`/`api`/`store` 均不得 import `sandbox`）。
   - 所有生产 `.go` 文件严格 <= 400 行、测试文件 <= 800 行。注意 `config/config.go`（约 384 行）与 `main.go`（约 388 行）已逼近红线，必须拆分 `config/sandbox.go` 与根包 `sandbox_wire.go`，禁止撑爆既有文件。
3. 安全红线：
   - 默认 fail-closed：`sandbox_enabled` 默认 `false`，`sandbox_require_approval` 默认 `true`。
   - `docker run` 参数硬编码不可被工具入参覆盖：`--rm`、`--network=none`、`--read-only`、`--tmpfs /tmp:rw,noexec,nosuid,size=64m`、`--cap-drop=ALL`、`--security-opt=no-new-privileges`、`--user=65534:65534`、`--memory`、`--cpus`、`--pids-limit=64`、`--name`。
   - 凭证零透传：执行子进程的 `Env` 必须过滤，绝不包含 `DEEPSEEK_API_KEY`、`API_AUTH_KEY`、`EMBED_API_KEY`；超时或取消必须调用 `docker rm -f <name>` 清理孤儿容器。
4. 按 Gate 0 -> Task 1 -> Task 2 -> Task 3 -> Task 4 -> Task 5 顺序 TDD 推进，每个 Task 必须做逆向突变验证（例如去掉 `--network=none` 或去掉 `docker rm -f` 时对应单测必红），每步独立 commit（不要 push）。
5. 全部完成后执行完整验证基线：
   - `GOWORK=off go build ./...`
   - `GOWORK=off go vet ./...`
   - `GOWORK=off go test -race ./... -count=1`
   - `GOWORK=off go test . -run 'TestArchitecture_' -count=1`
   - `python3 scripts/check_repo_hygiene.py --all`
   - `python3 scripts/check_repo_structure.py --all`
```

---

## [NOTE] Architectural Anti-Bloat Strategy (文件防膨胀与模块解耦战略)

1. **防膨胀切分**：
   - `config/config.go` 已有 ~384 行 → 新建 `config/sandbox.go` 定义 `SandboxConfig`、默认值与扁平 key 校验，`config/config.go` 仅挂载字段与 1 行调用。
   - `main.go` 已有 ~388 行 → 新建根包 `sandbox_wire.go` 负责按配置构造 `sandbox.DockerExecutor` 与注册 `run_python` 工具，`main.go` 仅增 1 行调用。
   - `sandbox/` 包内按正交职责拆分为 `sandbox/executor.go`、`sandbox/docker.go`、`sandbox/python_tool.go`，每个文件保持 ≤ 220 行。
2. **结构审计对齐**：
   - 若 `scripts/check_repo_structure.py` 或 `data/repo_structure.json` 检查顶层包列表，同步检查并确认 `python3 scripts/check_repo_structure.py --all` 通过。

---

## [NOTE] Active Frontier (Unblocked Tasks)

### Gate 0: Branch Isolation, Architecture Registration & Baseline [Tier: 1-Light]

**Files:**
- Place: `docs/adr/0028-sandbox-tool-execution.md`
- Place: `docs/implementation_plan_p14_sandbox.md`
- Modify: `architecture_test.go` (register `"agent-runtime/sandbox"` in `allowedInternalImports` and root `"agent-runtime"`)

**Step Breakdown:**
- [ ] Step 1: Confirm clean `master` (with P13 merged) and green `GOWORK=off go test -race ./... -count=1`.
- [ ] Step 2: Checkout branch `feat/p14-sandbox-tool`.
- [ ] Step 3: Commit ADR-0028, plan, and `architecture_test.go` whitelist entry: `docs(adr): add ADR-0028 and P14 plan for sandboxed tool execution`.

---

### Task 1: Sandbox Core — `Executor` 接口、受限缓冲与 `DockerExecutor` [Tier: 2-Standard]

**Files:**
- Create: `sandbox/executor.go` (`ExecRequest`, `ExecResult`, `Executor` interface, `limitedBuffer`, `UnavailableError` implementing `tool.TerminalClassifier`)
- Create: `sandbox/docker.go` (`DockerConfig`, `DockerExecutor`, `CommandRunner` seam for unit tests, hardened `docker run` argv builder, sanitized env filter, `docker rm -f` cleanup on timeout/cancel)
- Create: `sandbox/docker_test.go` (unit tests with mock runner + optional real-Docker integration test gated by `SANDBOX_DOCKER_TEST=1`)

**Interfaces:**
```go
// sandbox/executor.go
type ExecRequest struct {
    Code    string
    Timeout time.Duration
}

type ExecResult struct {
    ExitCode  int    `json:"exit_code"`
    Stdout    string `json:"stdout"`
    Stderr    string `json:"stderr"`
    TimedOut  bool   `json:"timed_out"`
    Truncated bool   `json:"truncated"`
}

type Executor interface {
    RunPython(ctx context.Context, req ExecRequest) (ExecResult, error)
}
```

**Subagent Prompt Scaffold:**
> "Implement Task 1 in `sandbox/` package:
> 1. In `sandbox/executor.go`: define `ExecRequest`, `ExecResult`, `Executor`, bounded `limitedBuffer` (default 8192 bytes per stream, sets `Truncated=true` with `\n[output truncated]`), and `UnavailableError` implementing `tool.TerminalClassifier` (`TerminalStatus() == "sandbox unavailable"`).
> 2. In `sandbox/docker.go`: implement `DockerExecutor` using `os/exec` behind a testable `CommandRunner` interface.
>    - Hardcode flags: `--rm`, `--network=none`, `--read-only`, `--tmpfs /tmp:rw,noexec,nosuid,size=64m`, `--cap-drop=ALL`, `--security-opt=no-new-privileges`, `--user=65534:65534`, `--memory=<N>m`, `--cpus=<C>`, `--pids-limit=64`, `--name=<unique>`.
>    - Pass code via stdin (`python3 -`) instead of shell interpolation to eliminate command injection.
>    - Build `cmd.Env` from an explicit minimal allowlist (`PATH`, `HOME`, `DOCKER_HOST`, `DOCKER_CONFIG`, `DOCKER_CERT_PATH`, `DOCKER_TLS_VERIFY`, `SYSTEMROOT`, `COMSPEC`) so `DEEPSEEK_API_KEY` / `API_AUTH_KEY` can NEVER leak.
>    - On context timeout or cancellation, invoke `docker rm -f <containerName>` with a short cleanup context (e.g., 3s).
> 3. In `sandbox/docker_test.go`: verify all security flags, env leak prevention, truncation boundary, timeout/cancel cleanup invocation, and daemon-unavailable classification. Add an opt-in real-Docker test guarded by `os.Getenv("SANDBOX_DOCKER_TEST") == "1"`.
> 4. Run `GOWORK=off go test -race ./sandbox/... -count=1` and `GOWORK=off go test . -run 'TestArchitecture_' -count=1`."

**Commit**: `feat(sandbox): add DockerExecutor with hard isolation and env filtering`

---

### Task 2: `PythonTool` 与 P13 HITL 审批流联动 [Tier: 2-Standard]

**Files:**
- Create: `sandbox/python_tool.go` (`PythonTool` implementing `tool.Tool` + `tool.ApprovalClassifier`, strict JSON arg validation, code size cap e.g. 16KB, optional timeout clamp to config max)
- Create: `sandbox/python_tool_test.go` (unit tests for spec, arg validation, `RequiresApproval()` default true / configurable false, non-zero exit code returned as JSON observation rather than Go error, `UnavailableError` bubbling up)

**Subagent Prompt Scaffold:**
> "Implement Task 2 in `sandbox/`:
> 1. Create `sandbox/python_tool.go` implementing `tool.Tool` (`run_python`) and `tool.ApprovalClassifier`.
>    - Input schema: `{"code": string (required, <= 16384 bytes), "timeout_seconds": integer (optional, clamped to executor max)}`.
>    - `RequiresApproval()` returns `t.requireApproval` (default `true`).
>    - Non-zero Python exit codes and timeouts return formatted JSON `ExecResult` with `err == nil` (Errors-As-Messages so the LLM can fix its code).
>    - Infrastructure errors (`UnavailableError`) return non-nil error so `agent.Run` terminates with `"sandbox unavailable"` via `TerminalClassifier`.
> 2. Write tests in `sandbox/python_tool_test.go`.
> 3. Run `GOWORK=off go test -race ./sandbox/... -count=1`."

**Commit**: `feat(sandbox): add run_python tool with HITL ApprovalClassifier`

---

### Task 3: Config, Metrics & Root Wiring（严守 400 行预算）[Tier: 2-Standard]

**Files:**
- Create: `config/sandbox.go` (parse & validate `sandbox_enabled`, `sandbox_image`, `sandbox_timeout_seconds`, `sandbox_memory_mb`, `sandbox_require_approval` + corresponding env vars)
- Modify: `config/config.go` & `config.yaml.example` (mount `Sandbox` config; keep `config/config.go <= 395` lines)
- Create: `config/sandbox_test.go` (unit tests for defaults, env override, invalid values fail-closed)
- Modify: `metrics/metrics.go` (add `agent_sandbox_runs_total{outcome}` and `agent_sandbox_duration_seconds`)
- Create: `sandbox_wire.go` (root package helper `wireSandboxTool(conf, reg)` that registers `run_python` only when `conf.SandboxEnabled == true` and wraps outcome metrics)
- Modify: `main.go` (1-line call to `wireSandboxTool`; keep `main.go <= 395` lines)

**Subagent Prompt Scaffold:**
> "Implement Task 3 across `config`, `metrics`, and root package:
> 1. Create `config/sandbox.go` and wire into `config/config.go` + `config.yaml.example`. Validate `sandbox_timeout_seconds > 0` and `sandbox_memory_mb >= 32` when enabled. Keep `config/config.go <= 395` lines.
> 2. Add sandbox run counter (`outcome` label: `ok`/`nonzero`/`timeout`/`error`) and duration histogram in `metrics/metrics.go`.
> 3. Create `sandbox_wire.go` in package `main` to register `run_python` when `conf.SandboxEnabled` is true (before `pool.Start()` and before `obs.WrapTool` so OTel automatically traces `execute_tool` spans!). Keep `main.go <= 395` lines.
> 4. Write `config/sandbox_test.go` and an end-to-end test proving `run_python` triggers HITL `waiting_approval`, does NOT invoke `Executor` before approval, and executes inside `Executor` after `POST /tasks/{id}/approve`.
> 5. Run `GOWORK=off go test -race ./... -count=1` and `GOWORK=off go test . -run 'TestArchitecture_' -count=1`."

**Commit**: `feat(sandbox): wire sandbox config, metrics, and HITL end-to-end integration`

---

### Task 4: Docs Sync & Full Baseline Verification [Tier: 1-Light]

**Files:**
- Update: `README.md` (document `run_python` sandbox tool, Docker isolation flags, and `sandbox_*` config keys)
- Update: `ARCHITECTURE.md` (add `sandbox/` to package topology table and ADR-0028 reference)
- Update: `CHANGELOG.md` (add under `[Unreleased] -> Added`)

**Final Verification Commands (ALL MUST PASS):**
```bash
GOWORK=off go build ./...
GOWORK=off go vet ./...
GOWORK=off go test -race ./... -count=1
GOWORK=off go test . -run 'TestArchitecture_' -count=1
python3 scripts/check_repo_hygiene.py --all
python3 scripts/check_repo_structure.py --all
```

**Commit**: `docs: document P14 sandboxed tool execution and Docker isolation`
