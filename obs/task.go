package obs

import (
	"context"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// StartTask 为一次任务执行创建根 span（invoke_agent）。
// 异步队列边界不传播 traceparent（ADR-0023 决策 4）：任务 span 是新 trace 的根；
// HTTP 入口的 trace 只能覆盖到入队为止。
func StartTask(ctx context.Context, taskID, sessionID, model string) (context.Context, trace.Span) {
	attrs := []attribute.KeyValue{
		attribute.String(attrOperationName, opInvokeAgent),
		attribute.String(attrAgentName, attrAgentRuntime),
		attribute.String(attrTaskID, taskID),
	}
	if model != "" {
		attrs = append(attrs, attribute.String(attrRequestModel, model))
	}
	if sessionID != "" {
		attrs = append(attrs, attribute.String(attrSessionHash, sessionHash(sessionID)))
	}
	return startSpan(ctx, opInvokeAgent, trace.SpanKindInternal, attrs...)
}
