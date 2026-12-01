# 贡献指南（Contributing）

感谢关注 **agent-runtime**。本项目以「标准库优先、显式验证、单一真相源」为原则。

## 先读

- [AGENTS.md](AGENTS.md)：仓库治理与工程红线（唯一 tracked 规则锚点）
- [ARCHITECTURE.md](ARCHITECTURE.md)：架构总览与不变量
- [docs/GO-STANDARDS.md](docs/GO-STANDARDS.md)：Go 编码规范

## 环境

- Go 1.26+。
- 所有 Go 命令显式加 `GOWORK=off`：仓库可能位于父级 `go.work` 之下，否则包解析会漂移。

## 分支与提交

- **不在 `main`/`master` 直接提交实现**；用 `<type>/<slug>` 分支，经 PR 合入。
- 使用 [Conventional Commits](https://www.conventionalcommits.org/)：`feat|fix|docs|test|chore|refactor|perf|ci`，按关注点拆分提交。
- 行尾固定 LF（见 `.gitattributes`）；仓库 hooks 在 `.githooks/`。

## 验证基线（提交前必须全绿）

```bash
GOWORK=off go build ./...
GOWORK=off go vet ./...
GOWORK=off go test -race ./... -count=1
GOWORK=off go test . -run 'TestArchitecture_' -count=1
python3 scripts/check_repo_hygiene.py --all
python3 scripts/check_repo_structure.py --all
```

- `exit 0` 不是正确性证据：关键缺陷须有**逆向突变测试**（去掉修复→转红）或评测 harness 实证。
- 依赖：默认零第三方依赖；新增依赖先立 ADR。

## 测试与架构约束

- 行为变更先写失败测试（TDD）；**不得**削弱或跳过既有断言。
- 架构门禁：`api` 不 import `worker`；`retrieval` 不 import `agent`/`worker`/`api`；生产文件 ≤400 行、测试文件 ≤800 行。

## PR 检查清单

- [ ] 分支基于最新 `master`，命名规范
- [ ] 本地验证基线全绿（粘贴关键输出/计数）
- [ ] 变更聚焦单一意图，含测试与相关文档/ADR 更新
- [ ] PR 描述写清动机、影响面、验证证据与回滚方式
