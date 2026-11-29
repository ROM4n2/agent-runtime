package obs

import (
	"net/http"
	"strings"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
)

// HTTPMiddleware 为业务路由创建 http.server span，并从请求头提取 W3C
// traceparent 续接上游链路（ADR-0023 决策 4）。探针与指标端点跳过：
// 它们由 LB/爬虫高频调用，采样会产生噪声而不是信号。
func HTTPMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" || r.URL.Path == "/metrics" {
			next.ServeHTTP(w, r)
			return
		}

		ctx := otel.GetTextMapPropagator().Extract(r.Context(), propagation.HeaderCarrier(r.Header))
		route := normalizeRoute(r.URL.Path)
		ctx, span := startSpan(ctx, "http.server", trace.SpanKindServer,
			attribute.String(attrHTTPMethod, r.Method),
			attribute.String(attrHTTPRoute, route),
		)
		defer span.End()

		sw := &statusWriter{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(sw, r.WithContext(ctx))

		span.SetAttributes(attribute.Int(attrHTTPStatus, sw.status))
		if sw.status >= http.StatusInternalServerError {
			span.SetStatus(codes.Error, "http_5xx")
		}
	})
}

// statusWriter 捕获状态码并保持 Flusher 能力：SSE handler 依赖 http.Flusher，
// 包装 ResponseWriter 时若不转发 Flush，流式推送会被静默缓冲到结束。
type statusWriter struct {
	http.ResponseWriter
	status int
}

func (w *statusWriter) WriteHeader(code int) {
	w.status = code
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusWriter) Write(b []byte) (int, error) {
	return w.ResponseWriter.Write(b)
}

func (w *statusWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// Unwrap 供 http.ResponseController 找到底层 writer（Go 1.20+ 的探测约定）。
func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// normalizeRoute 把路径中的资源 ID 折叠成 {id}，避免 http.route 高基数：
// /tasks/123/events 与 /tasks/456/events 必须是同一路由，否则指标/追踪后端
// 会被每个任务 ID 撑成一条独立序列。
// 规则：已知资源段（tasks/sessions）后的段一律视为 ID；其余段只在形态像
// 数字/UUID/长十六进制时替换。静态段（healthz、metrics）不受影响。
func normalizeRoute(path string) string {
	if path == "" {
		return "/"
	}
	segs := strings.Split(path, "/")
	for i := 1; i < len(segs); i++ {
		if segs[i] == "" {
			continue
		}
		if resourceSegment(segs[i-1]) || isOpaqueID(segs[i]) {
			segs[i] = "{id}"
		}
	}
	return strings.Join(segs, "/")
}

func resourceSegment(seg string) bool {
	return seg == "tasks" || seg == "sessions"
}

func isOpaqueID(seg string) bool {
	if seg == "" {
		return false
	}
	allDigits := true
	for _, r := range seg {
		if r < '0' || r > '9' {
			allDigits = false
			break
		}
	}
	if allDigits {
		return true
	}
	if len(seg) == 36 && strings.Count(seg, "-") == 4 {
		return true
	}
	if len(seg) < 16 {
		return false
	}
	for _, r := range seg {
		isHex := (r >= '0' && r <= '9') || (r >= 'a' && r <= 'f') || (r >= 'A' && r <= 'F')
		if !isHex && r != '-' {
			return false
		}
	}
	return true
}
