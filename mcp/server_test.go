package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"agent-runtime/agent/tool"
	"agent-runtime/llm"
)

func TestServe_InitializeListCallAndErrors(t *testing.T) {
	input := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"test","version":"1"}}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"calculate","arguments":{"expression":"2+3"}}}`,
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"calculate","arguments":{"expression":"1/0"}}}`,
		`{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"no_such_tool","arguments":{}}}`,
		`{"jsonrpc":"2.0","id":6,"method":"ping"}`,
	}, "\n") + "\n"

	var out bytes.Buffer
	if err := NewServer(tool.DefaultRegistry()).Serve(context.Background(), strings.NewReader(input), &out); err != nil {
		t.Fatalf("Serve: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 6 {
		t.Fatalf("responses = %d, want 6 (notification must not reply): %s", len(lines), out.String())
	}
	var init struct {
		ProtocolVersion string `json:"protocolVersion"`
		Capabilities    any    `json:"capabilities"`
	}
	decodeResult(t, lines[0], &init)
	if init.ProtocolVersion != ProtocolVersion {
		t.Fatalf("protocolVersion = %q", init.ProtocolVersion)
	}

	var list struct {
		Tools []ToolInfo `json:"tools"`
	}
	decodeResult(t, lines[1], &list)
	if len(list.Tools) < 2 {
		t.Fatalf("tools = %d, want >=2", len(list.Tools))
	}
	if list.Tools[0].InputSchema == nil {
		t.Fatal("tool inputSchema must not be nil")
	}

	var ok callResult
	decodeResult(t, lines[2], &ok)
	if ok.IsError || !strings.Contains(ok.Content[0].Text, "5") {
		t.Fatalf("calculate result = %+v, want 5", ok)
	}

	var execErr callResult
	decodeResult(t, lines[3], &execErr)
	if !execErr.IsError || !strings.Contains(execErr.Content[0].Text, "division by zero") {
		t.Fatalf("tool error = %+v, want isError with division by zero", execErr)
	}

	var unknown struct {
		Error *rpcError `json:"error"`
	}
	if err := json.Unmarshal([]byte(lines[4]), &unknown); err != nil {
		t.Fatal(err)
	}
	if unknown.Error == nil || unknown.Error.Code != codeInvalidParams {
		t.Fatalf("unknown tool error = %+v, want -32602", unknown.Error)
	}

	var ping struct {
		Result map[string]any `json:"result"`
	}
	if err := json.Unmarshal([]byte(lines[5]), &ping); err != nil || ping.Result == nil {
		t.Fatalf("ping response = %s", lines[5])
	}
}

func decodeResult(t *testing.T, line string, dst any) {
	t.Helper()
	var env struct {
		Result json.RawMessage `json:"result"`
		Error  *rpcError       `json:"error"`
	}
	if err := json.Unmarshal([]byte(line), &env); err != nil {
		t.Fatalf("decode response: %v (%s)", err, line)
	}
	if env.Error != nil {
		t.Fatalf("unexpected rpc error: %+v", env.Error)
	}
	if err := json.Unmarshal(env.Result, dst); err != nil {
		t.Fatalf("decode result: %v (%s)", err, string(env.Result))
	}
}

func TestServe_ParseErrorStillResponds(t *testing.T) {
	var out bytes.Buffer
	if err := NewServer(nil).Serve(context.Background(), strings.NewReader("not-json\n"), &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), `"code":-32700`) {
		t.Fatalf("parse error response = %s", out.String())
	}
}

// blockingTool 永远阻塞到 ctx 结束，用于验证 tools/call 的单次执行兜底超时。
type blockingTool struct{}

func (blockingTool) Spec() llm.Tool {
	return llm.Tool{Type: "function", Function: llm.FunctionSpec{Name: "block_forever"}}
}

func (blockingTool) Execute(ctx context.Context, args json.RawMessage) (string, error) {
	<-ctx.Done()
	return "", ctx.Err()
}

// TestToolTimeoutDefault 钉住运维可感知的默认兜底值：静默放大/删除它等于把
// 「工具卡死永久占用服务端」放回生产路径（改动须同步 ADR-0026）。
func TestToolTimeoutDefault(t *testing.T) {
	if ToolTimeout != 60*time.Second {
		t.Fatalf("ToolTimeout 默认值 = %v, want 60s", ToolTimeout)
	}
}

// TestServer_ToolExecutionTimeout 锁定 tools/call 的 deadline 兜底：
// 去掉修复后阻塞工具会拖到父 ctx（5s）才返回，elapsed>2s 使用例转红而非挂死。
func TestServer_ToolExecutionTimeout(t *testing.T) {
	old := ToolTimeout
	ToolTimeout = 100 * time.Millisecond
	defer func() { ToolTimeout = old }()

	reg := tool.NewRegistry()
	reg.Register(blockingTool{})

	input := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"block_forever","arguments":{}}}` + "\n"
	var out bytes.Buffer
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	start := time.Now()
	if err := NewServer(reg).Serve(ctx, strings.NewReader(input), &out); err != nil {
		t.Fatalf("Serve: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("工具执行兜底未生效：耗时 %v > 2s", elapsed)
	}
	var res callResult
	decodeResult(t, strings.TrimSpace(out.String()), &res)
	if !res.IsError {
		t.Fatalf("超时应返回 isError=true，got %+v", res)
	}
}

// TestServe_ZeroValueServer 锁定零值 Server 不再 panic：
// s.Registry 为 nil 时 tools/list 必须回落到默认工具集而不是空指针解引用。
func TestServe_ZeroValueServer(t *testing.T) {
	var s Server
	var out bytes.Buffer
	if err := s.Serve(context.Background(), strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`+"\n"), &out); err != nil {
		t.Fatalf("Serve: %v", err)
	}
	var list struct {
		Tools []ToolInfo `json:"tools"`
	}
	decodeResult(t, strings.TrimSpace(out.String()), &list)
	if len(list.Tools) < 2 {
		t.Fatalf("零值 Server tools=%d, want >=2（默认注册表）", len(list.Tools))
	}
}
