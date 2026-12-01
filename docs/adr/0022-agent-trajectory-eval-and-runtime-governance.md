# ADR-0022：Agent 轨迹评测与运行时治理（预算、工具白名单、审计）

- **日期**：2026-11-30
- **状态**：已实施（P11 里程碑）
- **上游依赖**：ADR-0008（Agent 工具循环）、ADR-0015（崩溃恢复）、ADR-0018（检索评测 harness）、ADR-0021（Token 成本可观测）
- **下游影响**：`agent.Limits` 与 `RunOptions.Limits`、`agent/engine.go` 循环、`worker.Pool` 终态映射与审计日志、`metrics` 两个治理计数、`config` 三个新键、`eval` 任务模型与聚合/报表、`cli.go` 评测门禁
- **上位规范**：`AGENTS.md`（零第三方依赖、生产文件 ≤400 行、`exit 0` 不是正确性证据）

---

## 背景与痛点

ADR-0018 的评测 harness 只回答「检索有没有帮助」：任务集以 `expect_docs` / `expect_spans` 为核心，判定的是引用命中。它无法回答 Agent 运行时真正要回答的三个问题：

1. **Agent 是否选对了工具、走对了轨迹？** 现有判定只看 `search_docs` 的引用，工具选择错误（该算不用算、该查不查）不会体现在成功率里。
2. **改动之后是变好还是变坏？** 单次成功率没有 `pass^k`（k 次重复全过）口径，模型抖动会被中位数掩盖；也没有按 tag 分组的回归视图。
3. **成本与权限有没有边界？** 运行时只有 `MaxAgentSteps=5` 与任务超时两条硬约束；单任务 token 无上限、工具面无白名单、超限没有审计记录。一个被提示注入诱导的循环可以在 5 步内烧掉任意 token。

因此本 ADR 把「可评测」与「可治理」作为同一组能力落地：评测产生可复现的轨迹证据，治理产生可验证的拦截事实。

---

## 决策

### 决策 1：任务模型增加 `kind`，检索任务保持向后兼容

`eval.Task` 新增字段：

```go
Kind         string   `json:"kind,omitempty"`          // 空 = retrieval（向后兼容）
ExpectTools  []string `json:"expect_tools,omitempty"`  // 按序子序列：允许中间夹杂其它工具
ForbidTools  []string `json:"forbid_tools,omitempty"`
ExpectAnswer []string `json:"expect_answer,omitempty"` // 全部子串命中才算通过
ForbidAnswer []string `json:"forbid_answer,omitempty"`
Tags         []string `json:"tags,omitempty"`
MaxSteps     int      `json:"max_steps,omitempty"`     // 0 = 不限制（仍受运行时常量约束）
```

- `kind` 为空按 `retrieval` 处理，既有 `retrieval_v1.json` 与全部既有测试不改语义。
- `agent` 任务不要求 `scope`（检索 scope 三分类对工具轨迹无意义）；`expect_docs` / `expect_spans` 必须为空。
- `agent` 任务必须至少声明一条可判定断言（`expect_tools` 或 `expect_answer`），否则视为任务集非法——「没有断言的任务」只会贡献一个看起来恒为成功的噪声样本。

### 决策 2：判定只用确定性规则，首错分类固定

`gradeAgent` 的判定顺序（首错按此优先级）：

1. 禁止工具被调用 → `forbidden-tool`
2. 期望工具未按序出现 → `missing-tool`
3. 禁止回答片段出现 → `forbidden-answer`
4. 期望回答片段未全部出现 → `wrong-answer`
5. 步数超过任务上限 → `too-many-steps`
6. 全部通过 → 成功

- 期望工具按「有序子序列」匹配：允许 `expect_tools=[calculate]` 的任务中间调用 `current_time`，但不允许顺序颠倒或缺失。这样既能断言关键轨迹，又不会把模型的合理补充判成失败。
- 不引入 LLM-as-Judge：判定必须可离线复算（ADR-0018 决策 2.2 的同一理由），judge 的方差会让回归门禁失去意义。
- `TaskResult` 新增 `ToolCalls int`、`Tags []string`（后者由任务回填，便于按标签聚合）。

### 决策 3：聚合增加 `pass@1` / `pass^k` 与按 tag 分组

- `pass@1` = 全部单次运行的成功率（现有 `success_median` 保留，二者口径不同：前者是比例，后者是分布）。
- `pass^k` = 对每个任务，k 次重复全部成功才计 1，再对任务取平均。它回答「稳定性」，是回归门禁的主指标。
- `success_by_tag`：把任务按 tag 归组后计算 `pass@1` 与任务数；无 tag 的任务归入 `untagged`。
- 报表新增「pass@1 / pass^k / 工具调用中位」列；标题按任务集类型切换（检索 → Agent 能力），避免把两类报表混读。

### 决策 4：评测门禁显式开启，退出码 3 只表示阈值未达标

- 新增 `-eval-min-pass <float>`（默认 0 = 不启用）。启用后：`pass@1 < 阈值` → 退出码 **3**；harness 故障仍为 1；未启用时行为与 ADR-0018 完全一致（跑完即 0，业务结论只在报表）。
- 退出码 3 是「显式门禁」的专用语义，不违背 ADR-0018「退出码不承载业务结论」——后者约束的是默认路径，门禁是调用方主动要求的判定。

### 决策 5：运行时治理参数下沉到 `agent.Limits`

```go
type Limits struct {
    MaxSteps     int      // 0 = MaxAgentSteps（5）
    MaxToolCalls int      // 0 = 不限制
    MaxTokens    int      // 0 = 不限制（prompt + completion 累计）
    AllowedTools []string // nil/空 = 全部允许
}
```

- 执行点：`RunWithOptions` 在每次上游调用前用当前消息做保守准入估算（大 prompt 直接拒绝，不先付费一次）；每步返回后优先用 API 实测 usage 结算，usage 缺失时用本轮 prompt 估算兜底；工具调用前检查白名单与调用计数。
- **Token 预算不是硬上限**：无 tokenizer 依赖时估算存在误差，准入可能偏保守、结算可能略超；但 usage 缺失不再让预算静默失效。取舍写在文档里而不是假装精确。
- 终止错误可归因：`ErrBudgetExceeded`（`agent budget exceeded: tokens 1234/1000`）与 `ErrToolNotAllowed`（`agent tool not allowed: shell`）。`worker` 用 `errors.Is` 映射为粗粒度终态 `budget exceeded` / `tool not allowed`，并按 `slog` 记一条审计（task_id、tool、decision、used/limit），**不记录工具参数与返回内容**。
- 白名单是安全边界而非建议：命中白名单外工具直接终止，不把错误喂回模型「自纠」——被注入的模型会换一个工具继续试。

### 决策 6：配置项与环境变量

| 配置键 | 环境变量 | 默认 | 语义 |
|---|---|---|---|
| `max_task_tokens` | `MAX_TASK_TOKENS` | 0 | 单任务 token 上限，0 = 不限 |
| `max_tool_calls` | `MAX_TOOL_CALLS` | 0 | 单任务工具调用上限，0 = 不限 |
| `tool_allowlist` | `TOOL_ALLOWLIST` | 空 | 逗号分隔白名单，空 = 全部允许 |

负值启动失败（与现有整数配置同一纪律：不静默纠正）。

---

## 被否决的方案

| 方案 | 否决理由 |
|---|---|
| LLM-as-Judge 评分 | 方差不可控、无法离线复算，回归门禁会变成「今天 judge 心情如何」 |
| 精确 token 预检 / 引入 tokenizer | 新增依赖且不同模型分词器不一致，估算误差反而制造假安全感 |
| 把预算写进 `POST /run` 请求体 | 扩大对外契约与鉴权面；当前阶段单租户，配置级预算足够 |
| 工具白名单命中后把错误喂回模型 | 提示注入场景下模型会换工具重试，白名单形同虚设 |
| 为评测单独建第二套 harness | 报表、聚合、复跑对账全部重复，且两套口径必然漂移 |

---

## 后果

**正向**
- 回归门禁有稳定指标：`pass^k` 直接回答「这次改动有没有让原本稳定的任务开始抖」。
- 成本与权限从「靠自觉」变成「可拦截、可审计、可计数」；面试叙事可落到具体拦截数字。
- 既有检索评测零改动兼容，任务集可渐进迁移。

**负向 / 代价**
- Agent 任务集需要人工维护断言；断言写错会把正确行为判成失败，必须靠 `-eval` 报表逐条核对。
- 软 token 边界最坏超支一次调用；白名单粒度是工具级，不是参数级。
- `eval.Task` 字段增多，JSON schema 校验分支变复杂（已由 `validate` 单点收口）。

---

## 验证口径

- `agent/limits_test.go`：token 超限、工具调用超限、白名单拒绝、正常路径四类；断言返回错误可被 `errors.Is` 识别且 trace 有对应 error 步。
- `worker`：四类终止错误映射到粗粒度终态；审计日志字段存在；指标计数递增。
- `eval`：`pass@1` / `pass^k` / `by_tag` 的构造样例断言；禁止工具与缺失工具的首错分类；门禁阈值 0/未达标/达标三态。
- `config`：三个新键的文件解析、环境变量覆盖、负值拒绝。
- 架构门禁：所有新增生产文件 ≤400 行；`agent` 仍不 import `metrics`/`worker`。

---

## 补记（2026-12-01，证据可复核性）

正文决策不变。落地事实：

1. **证据落盘补强**：`eval.TaskResult` 新增 `RawAnswer`（原始最终回答）与
   `ToolTrace []ToolCallEvidence{Name, Args, Result, CallID}`（按 trace 顺序，成功结果按 CallID
   回填，失败轨迹把 `KindError` 的粗分类记为 `error: <class>`；参数/结果取自
   `agent.TraceStep.Detail`，已被 `MaxTraceDetail` 截断）。两者随报表 JSON
   落盘，第三方可离线复核轨迹，不再只有 TaskID/Success/延迟/token 计数。
2. **未处理的任务集局限**：25 题中 13 题仅需 `calculate`、部分 `expect_answer` 与 prompt
   重合（如 a002 时区名）。这属任务集设计问题，需新题版 + 真实模型复跑 + HITL 核定，
   非证据代码可解，留作后续独立变更（见 `eval/tasks/agent_v1.md` 已知局限）。
3. **新增回归**：`TestRun_AgentGroupCapturesEvidence` 断言每次运行带 `RawAnswer`/`ToolTrace`
   并进入 JSON；`TestToolCallEvidence_CallIDBackfill` 覆盖成功结果回填与失败（KindError→error:）
   映射；均做逆向突变（去实现→转红）。
