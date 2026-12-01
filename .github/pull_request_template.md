## 动机 / 关联 issue

<!-- 为什么需要这次变更；Closes #xxx -->

## 变更要点

<!-- 逐条列出关键改动与关注点 -->

## 验证证据

- [ ] `GOWORK=off go build ./...`
- [ ] `GOWORK=off go vet ./...`
- [ ] `GOWORK=off go test -race ./... -count=1`
- [ ] `GOWORK=off go test . -run 'TestArchitecture_' -count=1`
- [ ] `python3 scripts/check_repo_hygiene.py --all` 与 `python3 scripts/check_repo_structure.py --all`

<!-- 粘贴关键输出/测试计数；关键缺陷请给出逆向突变或 harness 实证 -->

## 风险与回滚

<!-- 影响面、兼容性、回滚方式 -->
