package obs

import (
	"context"
	"encoding/json"

	"agent-runtime/agent/tool"
	"agent-runtime/llm"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// WrapTool 给工具执行加 execute_tool span。只记录工具名与错误分类，
// 参数与返回值一律不采集（可能含用户数据，ADR-0023 决策 3）。
func WrapTool(inner tool.Tool) tool.Tool {
	if inner == nil {
		return nil
	}
	return &spanTool{inner: inner, name: inner.Spec().Function.Name}
}

type spanTool struct {
	inner tool.Tool
	name  string
}

func (t *spanTool) Spec() llm.Tool { return t.inner.Spec() }

// RequiresApproval 透传内层工具的可选审批契约（ADR-0027 决策 2）。
//
// 装饰器必须显式透传：agent 用类型断言识别 ApprovalClassifier，若 spanTool 不实现它，
// 生产装配（main 对所有工具调用 obs.WrapTool）会让高危工具静默绕过人工审批——
// 单测里不加装饰器永远是绿的，缺陷只在生产路径出现。
func (t *spanTool) RequiresApproval() bool {
	ac, ok := t.inner.(tool.ApprovalClassifier)
	return ok && ac.RequiresApproval()
}

func (t *spanTool) Execute(ctx context.Context, args json.RawMessage) (string, error) {
	ctx, span := startSpan(ctx, opExecuteTool, trace.SpanKindInternal,
		attribute.String(attrOperationName, opExecuteTool),
		attribute.String(attrToolName, t.name),
	)
	defer span.End()

	out, err := t.inner.Execute(ctx, args)
	if err != nil {
		markError(span, err)
		return out, err
	}
	return out, nil
}
