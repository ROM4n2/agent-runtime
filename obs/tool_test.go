package obs

import (
	"agent-runtime/agent/tool"
	"agent-runtime/llm"
	"context"
	"encoding/json"
	"testing"
)

// approvalTool 声明需要人工审批的假工具。
type approvalTool struct{ requires bool }

func (a approvalTool) Spec() llm.Tool {
	return llm.Tool{Type: "function", Function: llm.FunctionSpec{Name: "write_action"}}
}

func (a approvalTool) Execute(ctx context.Context, args json.RawMessage) (string, error) {
	return "ok", nil
}

func (a approvalTool) RequiresApproval() bool { return a.requires }

// TestWrapTool_ForwardsApprovalClassifier 是 ADR-0027 的生产路径守护：
// main 对所有已注册工具统一套 span 装饰器，装饰器若丢掉 ApprovalClassifier，
// 高危工具就会在真实部署里静默跳过人工审批，而 agent 单测全绿。
func TestWrapTool_ForwardsApprovalClassifier(t *testing.T) {
	wrapped := WrapTool(approvalTool{requires: true})
	ac, ok := wrapped.(tool.ApprovalClassifier)
	if !ok {
		t.Fatal("spanTool does not implement tool.ApprovalClassifier: approval would be bypassed")
	}
	if !ac.RequiresApproval() {
		t.Fatal("RequiresApproval lost through the span decorator")
	}
	// 内层未声明风险时不得凭空要求审批，否则每次工具调用都会挂起。
	safe := WrapTool(approvalTool{requires: false})
	if safe.(tool.ApprovalClassifier).RequiresApproval() {
		t.Fatal("safe tool reported as requiring approval")
	}
}
