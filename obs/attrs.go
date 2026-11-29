package obs

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"

	"agent-runtime/agent"
)

// GenAI 语义约定属性键（ADR-0023 决策 2）。集中定义而不是散落在各 span 调用点：
// 升级 semconv 版本时只改这里；也避免拼写漂移让后端识别不到。
const (
	attrOperationName = "gen_ai.operation.name"
	attrSystem        = "gen_ai.system"
	attrRequestModel  = "gen_ai.request.model"
	attrInputTokens   = "gen_ai.usage.input_tokens"
	attrOutputTokens  = "gen_ai.usage.output_tokens"
	attrFinishReasons = "gen_ai.response.finish_reasons"
	attrAgentName     = "gen_ai.agent.name"
	attrToolName      = "gen_ai.tool.name"
	attrPromptLength  = "gen_ai.prompt.length"
	attrOutputLength  = "gen_ai.completion.length"

	attrTaskID       = "task.id"
	attrSessionHash  = "session.id_hash"
	attrErrorType    = "error.type"
	attrHTTPMethod   = "http.request.method"
	attrHTTPRoute    = "http.route"
	attrHTTPStatus   = "http.response.status_code"
	attrServiceName  = "service.name"
	attrAgentRuntime = "agent-runtime"
)

// 操作名常量：与后端按 gen_ai.operation.name 聚合的约定一致。
const (
	opInvokeAgent = "invoke_agent"
	opChat        = "chat"
	opExecuteTool = "execute_tool"
)

// sessionHash 把调用方会话 ID 哈希后记录。session id 可能被塞入业务标识，
// 原值不进 trace（ADR-0023 决策 3 的零 PII 红线）；12 位十六进制足够关联，
// 不构造可逆映射。
func sessionHash(id string) string {
	sum := sha256.Sum256([]byte(id))
	return hex.EncodeToString(sum[:])[:12]
}

// classifyError 把错误映射成可聚合的粗分类，绝不返回错误全文：
// 上游 HTTP 响应体可能含配额、账单、密钥片段（ADR-0023 决策 3）。
func classifyError(err error) string {
	switch {
	case err == nil:
		return ""
	case errors.Is(err, agent.ErrBudgetExceeded):
		return "budget_exceeded"
	case errors.Is(err, agent.ErrToolNotAllowed):
		return "tool_not_allowed"
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, context.Canceled):
		return "canceled"
	default:
		return "upstream_error"
	}
}
