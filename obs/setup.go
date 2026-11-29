// Package obs 提供 OpenTelemetry GenAI 链路追踪（ADR-0023）。
//
// 设计边界：agent/llm 包不 import otel，本包用装饰器（WrapChatter / WrapTool）
// 与任务根 span（StartTask）注入观测，保持认知内核与协议无关。
// 零内容采集：只记长度、token、模型名、工具名与错误分类，绝不记 prompt/
// completion/工具参数/上游响应体。
package obs

import (
	"context"
	"fmt"
	"net/url"
	"strings"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
)

const instrumentationName = "agent-runtime/obs"

// Config 是观测层启动配置；Endpoint 为空 = 完全关闭（noop）。
type Config struct {
	Endpoint    string  // OTLP/HTTP 端点，如 http://127.0.0.1:4318
	ServiceName string  // 默认 agent-runtime
	SampleRatio float64 // [0,1]，根 span 采样率
}

// Setup 构造 TracerProvider 并安装全局 provider/propagator。
// 返回的 shutdown 必须在进程退出前调用（带超时），负责 flush 未发送 span。
// 端点为空时返回 noop shutdown：不构造 exporter、不起后台 goroutine。
func Setup(ctx context.Context, cfg Config) (func(context.Context) error, error) {
	// 传播器与采样率无关：即使 trace 关闭，也要能解析上游 traceparent。
	otel.SetTextMapPropagator(propagation.TraceContext{})

	if cfg.Endpoint == "" {
		return func(context.Context) error { return nil }, nil
	}
	if cfg.SampleRatio < 0 || cfg.SampleRatio > 1 {
		return nil, fmt.Errorf("obs: sample ratio must be in [0,1], got %v", cfg.SampleRatio)
	}
	if cfg.ServiceName == "" {
		cfg.ServiceName = attrAgentRuntime
	}

	// WithEndpointURL 不自动补默认信号路径：URL 无 path 时会发到 "/"。
	// 这里显式补 /v1/traces，同时容忍裸 host:port 写法。
	endpoint := normalizeEndpoint(cfg.Endpoint)
	opts := []otlptracehttp.Option{
		otlptracehttp.WithEndpointURL(endpoint),
		otlptracehttp.WithTimeout(5 * time.Second),
	}
	// 本地 collector 通常无 TLS；显式声明而非依赖 URL 猜测。
	if strings.HasPrefix(endpoint, "http://") {
		opts = append(opts, otlptracehttp.WithInsecure())
	}
	exp, err := otlptracehttp.New(ctx, opts...)
	if err != nil {
		return nil, fmt.Errorf("obs: create otlp exporter: %w", err)
	}

	res := resource.NewSchemaless(
		attribute.String(attrServiceName, cfg.ServiceName),
		attribute.String("service.version", "dev"),
	)
	tp := sdktrace.NewTracerProvider(
		sdktrace.WithBatcher(exp, sdktrace.WithBatchTimeout(5*time.Second)),
		sdktrace.WithResource(res),
		sdktrace.WithSampler(sdktrace.ParentBased(sdktrace.TraceIDRatioBased(cfg.SampleRatio))),
	)
	otel.SetTracerProvider(tp)

	return func(shutdownCtx context.Context) error {
		return tp.Shutdown(shutdownCtx)
	}, nil
}

// normalizeEndpoint 补全 scheme 与 OTLP/HTTP traces 路径。
// 约定：otel_endpoint 配成 http://host:4318 或 host:4318 均可；显式带 path
// （如反向代理 /otlp）时原样保留。
func normalizeEndpoint(raw string) string {
	if !strings.Contains(raw, "://") {
		raw = "http://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil {
		return raw
	}
	if u.Path == "" || u.Path == "/" {
		u.Path = "/v1/traces"
	}
	return u.String()
}
