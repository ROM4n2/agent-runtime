package obs

import (
	"context"

	"agent-runtime/agent"
	"agent-runtime/llm"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

// codesError 是 span 状态的错误码别名，避免每个文件重复 import codes。
const codesError = codes.Error

// chatOptions 是 WrapChatter 的可选参数。
type chatOptions struct{ model string }

// Option 配置 chatter 装饰器。
type Option func(*chatOptions)

// WithModel 记录 gen_ai.request.model（模型名不是敏感信息）。
func WithModel(model string) Option {
	return func(o *chatOptions) { o.model = model }
}

// WrapChatter 给任意 Chatter 加 chat span。若内层支持流式（StreamingChatter），
// 返回的装饰器同样实现该接口——否则 agent 会静默退化为非流式，SSE 打字机失效。
func WrapChatter(inner agent.Chatter, opts ...Option) agent.Chatter {
	if inner == nil {
		return nil
	}
	o := chatOptions{}
	for _, fn := range opts {
		fn(&o)
	}
	if sc, ok := inner.(llm.StreamingChatter); ok {
		return &streamingChatter{inner: inner, sc: sc, opts: o}
	}
	return &chatter{inner: inner, opts: o}
}

type chatter struct {
	inner agent.Chatter
	opts  chatOptions
}

func (c *chatter) ChatWithTools(ctx context.Context, msgs []llm.Message, tools []llm.Tool) (*llm.AssistantTurn, error) {
	return c.opts.call(ctx, msgs, func(ctx context.Context) (*llm.AssistantTurn, error) {
		return c.inner.ChatWithTools(ctx, msgs, tools)
	})
}

type streamingChatter struct {
	inner agent.Chatter
	sc    llm.StreamingChatter
	opts  chatOptions
}

func (c *streamingChatter) ChatWithTools(ctx context.Context, msgs []llm.Message, tools []llm.Tool) (*llm.AssistantTurn, error) {
	return c.opts.call(ctx, msgs, func(ctx context.Context) (*llm.AssistantTurn, error) {
		return c.inner.ChatWithTools(ctx, msgs, tools)
	})
}

func (c *streamingChatter) ChatWithToolsStream(ctx context.Context, msgs []llm.Message, tools []llm.Tool, onDelta llm.DeltaHandler) (*llm.AssistantTurn, error) {
	return c.opts.call(ctx, msgs, func(ctx context.Context) (*llm.AssistantTurn, error) {
		return c.sc.ChatWithToolsStream(ctx, msgs, tools, onDelta)
	})
}

// call 包一层 chat span：开始前只记录长度，结束后记录 token 与结束原因。
// 不记录消息内容、模型回答、工具参数（ADR-0023 决策 3）。
func (o chatOptions) call(ctx context.Context, msgs []llm.Message, invoke func(context.Context) (*llm.AssistantTurn, error)) (*llm.AssistantTurn, error) {
	attrs := []attribute.KeyValue{
		attribute.String(attrOperationName, opChat),
		attribute.String(attrSystem, "deepseek"),
		attribute.Int(attrPromptLength, promptLength(msgs)),
	}
	if o.model != "" {
		attrs = append(attrs, attribute.String(attrRequestModel, o.model))
	}
	ctx, span := startSpan(ctx, opChat, trace.SpanKindClient, attrs...)
	defer span.End()

	turn, err := invoke(ctx)
	if err != nil {
		markError(span, err)
		return nil, err
	}
	if turn == nil {
		return nil, nil
	}
	span.SetAttributes(
		attribute.Int(attrOutputLength, len([]rune(turn.Content))),
		attribute.Int(attrInputTokens, turn.Usage.PromptTokens),
		attribute.Int(attrOutputTokens, turn.Usage.CompletionTokens),
	)
	span.SetAttributes(attribute.String(attrFinishReasons, finishReason(turn)))
	return turn, nil
}

// promptLength 统计输入消息的字符数（不含内容本身）。
func promptLength(msgs []llm.Message) int {
	n := 0
	for _, m := range msgs {
		n += len([]rune(m.Content))
	}
	return n
}

// finishReason 把一轮返回归类成 stop / tool_calls：两者是排障时最有用的区分
// （模型为何停下），比原始 finish_reason 字符串更稳定。
func finishReason(turn *llm.AssistantTurn) string {
	if len(turn.ToolCalls) > 0 {
		return "tool_calls"
	}
	return "stop"
}
