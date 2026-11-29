package obs

import (
	"context"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// startSpan 是唯一的 span 入口：每次调用都从当前全局 provider 取 Tracer，
// 避免包级 Tracer 在 Setup 之前初始化而绑定到 noop provider（常见坑）。
func startSpan(ctx context.Context, name string, kind trace.SpanKind, attrs ...attribute.KeyValue) (context.Context, trace.Span) {
	return otel.Tracer(instrumentationName).Start(ctx, name,
		trace.WithSpanKind(kind),
		trace.WithAttributes(attrs...),
	)
}

// markError 记录错误分类与 span 状态。禁止用 RecordError：它会把错误全文
// （可能含上游响应体/密钥片段）写进 span event。
func markError(span trace.Span, err error) {
	if err == nil {
		return
	}
	kind := classifyError(err)
	span.SetAttributes(attribute.String(attrErrorType, kind))
	span.SetStatus(codesError, kind)
}
