# 安全策略（Security Policy）

## 报告漏洞

请**勿**在公开 issue 中披露安全问题。请通过 GitHub Security Advisories（仓库 **Security → Report a vulnerability**）或私下联系维护者（[@ROM4n2](https://github.com/ROM4n2)）报告，并附复现步骤与影响面。我们会在合理时间内确认并修复。

## 支持版本

项目处于活跃开发期，仅最新 `master` 受支持；暂无长期维护版本分叉。

## 安全边界（部署前必读）

- **鉴权 fail-closed**：生产必须设置 `API_AUTH_KEY`；未设置时服务默认拒绝启动，仅本地演示可用 `-dev` 豁免。
- **密钥不入库**：含密钥的 `config.yaml` 不入 Git（示例见 `config.yaml.example`）；`.env` 已在 `.gitignore`。
- **MCP 服务端（`-mcp-server`）**：无鉴权、无工具白名单，只应被本机受信任进程拉起，**切勿暴露公网**。
- **MCP 客户端（`-mcp-upstream`）**：会启动外部子进程，只接可信 server。
- 限流与常量时间鉴权见 [ADR-0024](docs/adr/0024-security-baseline-auth-and-limiter.md)；业务路由走完整中间件链，而 `/healthz`、`/metrics`、`/` 仅走 Recover→RequestID。
