package obs

import (
	"agent-runtime/agent"
	"agent-runtime/agent/tool"
	"agent-runtime/llm"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

// withRecorder 安装内存 exporter 作为全局 provider，测试结束恢复原 provider。
func withRecorder(t *testing.T) *tracetest.InMemoryExporter {
	t.Helper()
	exp := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exp))
	prev := otel.GetTracerProvider()
	otel.SetTracerProvider(tp)
	t.Cleanup(func() {
		_ = tp.Shutdown(context.Background())
		otel.SetTracerProvider(prev)
	})
	return exp
}

func attrValue(attrs []attribute.KeyValue, key string) (string, bool) {
	for _, kv := range attrs {
		if string(kv.Key) == key {
			return kv.Value.Emit(), true
		}
	}
	return "", false
}

func findSpan(spans tracetest.SpanStubs, name string) (tracetest.SpanStub, bool) {
	for _, s := range spans {
		if s.Name == name {
			return s, true
		}
	}
	return tracetest.SpanStub{}, false
}

// fakeChatter 返回固定 usage，并记录收到的消息。
type fakeChatter struct {
	usage llm.Usage
}

func (f *fakeChatter) ChatWithTools(ctx context.Context, _ []llm.Message, _ []llm.Tool) (*llm.AssistantTurn, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return &llm.AssistantTurn{Content: "secret-answer", Usage: f.usage}, nil
}

type fakeStreamingChatter struct{ fakeChatter }

func (f *fakeStreamingChatter) ChatWithToolsStream(ctx context.Context, msgs []llm.Message, tools []llm.Tool, _ llm.DeltaHandler) (*llm.AssistantTurn, error) {
	return f.ChatWithTools(ctx, msgs, tools)
}

func TestSetup_EmptyEndpointIsNoop(t *testing.T) {
	shutdown, err := Setup(context.Background(), Config{})
	if err != nil {
		t.Fatalf("Setup: %v", err)
	}
	if err := shutdown(context.Background()); err != nil {
		t.Fatalf("noop shutdown: %v", err)
	}
}

func TestSetup_InvalidRatioRejected(t *testing.T) {
	if _, err := Setup(context.Background(), Config{Endpoint: "http://127.0.0.1:4318", SampleRatio: 1.5}); err == nil {
		t.Fatal("ratio 1.5 must be rejected")
	}
}

// TestChatSpan_AttributesAndRedaction 断言 chat span 的父子关系、token 属性，
// 且 prompt/answer 原文绝不出现在 span 属性里（ADR-0023 决策 3）。
func TestChatSpan_AttributesAndRedaction(t *testing.T) {
	exp := withRecorder(t)
	ctx, taskSpan := StartTask(context.Background(), "task-1", "session-xyz", "deepseek-flash")
	defer taskSpan.End()

	c := WrapChatter(&fakeChatter{usage: llm.Usage{PromptTokens: 11, CompletionTokens: 7}}, WithModel("deepseek-flash"))
	_, err := c.ChatWithTools(ctx, []llm.Message{{Role: "user", Content: "secret-prompt-abc"}}, nil)
	if err != nil {
		t.Fatalf("ChatWithTools: %v", err)
	}

	chat, ok := findSpan(exp.GetSpans(), opChat)
	if !ok {
		t.Fatal("chat span missing")
	}
	if chat.Parent.SpanID() != taskSpan.SpanContext().SpanID() {
		t.Errorf("chat parent = %s, want task span %s", chat.Parent.SpanID(), taskSpan.SpanContext().SpanID())
	}
	if v, _ := attrValue(chat.Attributes, attrInputTokens); v != "11" {
		t.Errorf("input tokens attr = %q, want 11", v)
	}
	if v, _ := attrValue(chat.Attributes, attrOutputTokens); v != "7" {
		t.Errorf("output tokens attr = %q, want 7", v)
	}
	if v, _ := attrValue(chat.Attributes, attrRequestModel); v != "deepseek-flash" {
		t.Errorf("model attr = %q", v)
	}
	for _, kv := range chat.Attributes {
		if strings.Contains(kv.Value.Emit(), "secret") {
			t.Fatalf("span attribute %s leaked content: %q", kv.Key, kv.Value.Emit())
		}
	}
}

func TestWrapChatter_PreservesStreaming(t *testing.T) {
	inner := &fakeStreamingChatter{}
	if _, ok := WrapChatter(inner).(llm.StreamingChatter); !ok {
		t.Fatal("wrapper must implement StreamingChatter when inner does")
	}
	if _, ok := WrapChatter(&fakeChatter{}).(llm.StreamingChatter); ok {
		t.Fatal("wrapper must not claim streaming for non-streaming inner")
	}
}

type fakeTool struct{ name string }

func (f *fakeTool) Spec() llm.Tool {
	return llm.Tool{Type: "function", Function: llm.FunctionSpec{Name: f.name, Parameters: map[string]any{"type": "object"}}}
}

func (f *fakeTool) Execute(context.Context, json.RawMessage) (string, error) { return "ok", nil }

func TestToolSpan(t *testing.T) {
	exp := withRecorder(t)
	ctx, taskSpan := StartTask(context.Background(), "task-2", "", "")
	defer taskSpan.End()

	out, err := WrapTool(&fakeTool{name: "calculate"}).Execute(ctx, json.RawMessage(`{"expression":"1+1"}`))
	if err != nil || out != "ok" {
		t.Fatalf("Execute = %q, %v", out, err)
	}

	sp, ok := findSpan(exp.GetSpans(), opExecuteTool)
	if !ok {
		t.Fatal("execute_tool span missing")
	}
	if sp.Parent.SpanID() != taskSpan.SpanContext().SpanID() {
		t.Errorf("tool parent mismatch")
	}
	if v, _ := attrValue(sp.Attributes, attrToolName); v != "calculate" {
		t.Errorf("tool name attr = %q", v)
	}
}

func TestHTTPMiddleware_TraceparentAndStatus(t *testing.T) {
	exp := withRecorder(t)
	const traceID = "4bf92f3577b34da6a3ce929d0e0e4736"
	const parentID = "00f067aa0ba902b7"

	h := HTTPMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	req := httptest.NewRequest(http.MethodGet, "/tasks/abc", nil)
	req.Header.Set("traceparent", "00-"+traceID+"-"+parentID+"-01")
	h.ServeHTTP(httptest.NewRecorder(), req)

	sp, ok := findSpan(exp.GetSpans(), "http.server")
	if !ok {
		t.Fatal("http.server span missing")
	}
	if got := sp.SpanContext.TraceID().String(); got != traceID {
		t.Errorf("trace id = %s, want %s (traceparent extraction)", got, traceID)
	}
	if v, _ := attrValue(sp.Attributes, attrHTTPStatus); v != "503" {
		t.Errorf("status attr = %q", v)
	}
	if sp.Status.Code != codes.Error {
		t.Errorf("status code = %v, want Error for 5xx", sp.Status.Code)
	}
}

func TestHTTPMiddleware_SkipsProbes(t *testing.T) {
	exp := withRecorder(t)
	h := HTTPMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/healthz", nil))
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if spans := exp.GetSpans(); len(spans) != 0 {
		t.Fatalf("probe endpoints must not create spans, got %d", len(spans))
	}
}

// TestSetup_ExportsOTLP 用假 OTLP 端点证明：span 会被批量导出，路径正确，
// 且 shutdown 负责 flush（不是「配置了就等于导出」）。
func TestSetup_ExportsOTLP(t *testing.T) {
	var hits atomic.Int64
	var lastPath atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		lastPath.Store(r.URL.Path)
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/x-protobuf")
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	shutdown, err := Setup(context.Background(), Config{Endpoint: srv.URL, ServiceName: "test-svc", SampleRatio: 1})
	if err != nil {
		t.Fatalf("Setup: %v", err)
	}
	_, span := StartTask(context.Background(), "task-otlp", "", "")
	span.End()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := shutdown(ctx); err != nil {
		t.Fatalf("shutdown: %v", err)
	}
	if hits.Load() == 0 {
		t.Fatal("no OTLP export request observed")
	}
	if got := lastPath.Load(); got != "/v1/traces" {
		t.Fatalf("export path = %v, want /v1/traces", got)
	}
}

// TestNormalizeRoute 锁定 http.route 低基数口径：ID 段折叠，静态段保留。
func TestNormalizeRoute(t *testing.T) {
	cases := map[string]string{
		"/tasks/123":             "/tasks/{id}",
		"/tasks/123/events":      "/tasks/{id}/events",
		"/tasks/123/cancel":      "/tasks/{id}/cancel",
		"/sessions/abc":          "/sessions/{id}",
		"/sessions/abc/messages": "/sessions/{id}/messages",
		"/tasks/4bf92f35-77b3-4da6-a3ce-929d0e0e4736": "/tasks/{id}",
		"/healthz": "/healthz",
		"/metrics": "/metrics",
		"/":        "/",
	}
	for in, want := range cases {
		if got := normalizeRoute(in); got != want {
			t.Errorf("normalizeRoute(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestClassifyError(t *testing.T) {
	cases := []struct {
		err  error
		want string
	}{
		{agent.ErrBudgetExceeded, "budget_exceeded"},
		{agent.ErrToolNotAllowed, "tool_not_allowed"},
		{context.DeadlineExceeded, "timeout"},
		{context.Canceled, "canceled"},
		{io.ErrUnexpectedEOF, "upstream_error"},
	}
	for _, c := range cases {
		if got := classifyError(c.err); got != c.want {
			t.Errorf("classifyError(%v) = %q, want %q", c.err, got, c.want)
		}
	}
}

// 确保装饰器仍满足 Tool 接口（编译期契约）。
var _ tool.Tool = (*fakeTool)(nil)
