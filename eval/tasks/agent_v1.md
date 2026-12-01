# eval/tasks — Agent 轨迹评测任务集 v1（草案）

本文件是 ADR-0022 的 Agent 轨迹任务集。与 `retrieval_v1.json` 的分工：

| 任务集 | 回答的问题 | 判定口径 |
| --- | --- | --- |
| `retrieval_v1.json` | 检索有没有帮助、引用是否命中 | 引用 doc_id + span 覆盖率（ADR-0018） |
| `agent_v1.json` | Agent 是否选对工具、走对轨迹、答对内容 | 工具有序子序列 + 答案片段 + 禁止项（ADR-0022） |

## 当前状态：v1（25 条，2026-11-30 真实模型核定）

- 25 条任务，覆盖：单工具、无工具、禁止工具、多工具顺序、负号/小数、工具失败、时区。
- 真实模型证据：`docs/eval/2026-11-30-agent25/2026-11-30-agent-r3.md`（N=3，25/25，pass@k=1.00）。
- `expect_answer` 只写确定性片段（数字/单位/时区名），不写模型措辞；`a002` 起同时断言工具与回答文本。
- CI 用脚本化假 LLM（`eval/agent_eval_test.go`）验证 harness 自身；
  真实模型跑法见下方命令，证据已在本文件状态行登记。

## 纪律

- 任务集先于运行入仓；禁止跑完挑题或按结果改断言（ADR-0018 防共谋纪律同款）。
- `expect_tools` 是**有序子序列**：允许中间夹杂其它工具，不允许顺序颠倒或缺失。
- `expect_answer` 是**全部子串命中**；宁可少写断言，也不要把模型措辞写死。
- 组固定为 `agent`：不注册 `search_docs`，检索质量由 baseline/lexical/hybrid 组单独回答。
- 每条任务必须至少有一条断言（schema 强制），无断言任务 = 恒成功噪声。

## 跑法

```bash
# 真实模型（需要 DEEPSEEK_API_KEY；repeat=3 才有 pass^k 意义）
GOWORK=off go run . -eval -group agent -set eval/tasks/agent_v1.json -repeat 3 \
  -out docs/eval -eval-min-pass 0.6

# 只验证 harness（零凭证，CI 同款）
GOWORK=off go test ./eval/ -run 'TestRun_AgentGroupEndToEnd|TestGradeAgent' -count=1
```

退出码：0 = 跑完（默认）；1 = harness 故障；3 = 显式门禁未达标。

## 已知局限

- 25 条任务规模可支撑组级 pass@1/pass^k 与首错分布；跨模型比较仍须锁定
  `TemplateVersion` 与 `Model`（报表「环境」节已记录）。
- 答案片段匹配区分大小写与空白；模型措辞变化可能造成 false negative，
  需在报表「首错 Top3」里观察 `wrong-answer` 比例后调整断言。
- 证据可复核性（2026-12-01 起）：报表 JSON 逐任务明细新增 `RawAnswer` 与
  `ToolTrace`（工具名/参数/结果），第三方可离线复核轨迹；此前只有计数。
  任务集本身的局限仍在：25 题中 13 题仅需 `calculate`、部分 `expect_answer`
  与 prompt 重合（如 a002 的时区名）——这些需改题 + 真实模型复跑 + HITL 核定，
  属后续独立变更，未在本次证据强化中处理。