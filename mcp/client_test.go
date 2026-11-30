package mcp

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"agent-runtime/agent/tool"
)

// TestMCPHelperServer 是测试用子进程入口：通过 MCP stdio 暴露默认工具。
func TestMCPHelperServer(t *testing.T) {
	if os.Getenv("AGENT_RUNTIME_MCP_HELPER") != "1" {
		t.Skip("helper process only")
	}
	if err := NewServer(tool.DefaultRegistry()).Serve(context.Background(), os.Stdin, os.Stdout); err != nil {
		t.Fatal(err)
	}
}

func TestClient_InitializeListCallAndError(t *testing.T) {
	t.Setenv("AGENT_RUNTIME_MCP_HELPER", "1")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	c, err := Start(ctx, os.Args[0], "-test.run=^TestMCPHelperServer$")
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() {
		if err := c.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
	}()

	tools := c.Tools()
	var calc tool.Tool
	for _, tl := range tools {
		if tl.Spec().Function.Name == "calculate" {
			calc = tl
			break
		}
	}
	if calc == nil {
		t.Fatalf("calculate not discovered; tools=%v", c.ToolInfos())
	}
	out, err := calc.Execute(ctx, json.RawMessage(`{"expression":"7*6"}`))
	if err != nil {
		t.Fatalf("calculate execute: %v", err)
	}
	if strings.TrimSpace(out) != "42" {
		t.Fatalf("calculate result = %q, want 42", out)
	}

	if _, err := calc.Execute(ctx, json.RawMessage(`{"expression":"1/0"}`)); err == nil {
		t.Fatal("expected remote tool error")
	} else if !strings.Contains(err.Error(), "division by zero") {
		t.Fatalf("remote error = %v, want division by zero", err)
	}
}

func TestClient_CancelDuringCall(t *testing.T) {
	t.Setenv("AGENT_RUNTIME_MCP_HELPER", "1")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	c, err := Start(ctx, os.Args[0], "-test.run=^TestMCPHelperServer$")
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer c.Close()

	// 用一个已取消的 ctx 发请求：必须在等待响应前返回，不能挂死。
	cctx, ccancel := context.WithCancel(context.Background())
	ccancel()
	if _, err := c.Call(cctx, "calculate", json.RawMessage(`{"expression":"1+1"}`)); err == nil {
		t.Fatal("expected context cancellation")
	}
}
