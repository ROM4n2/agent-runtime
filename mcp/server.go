package mcp

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"time"

	"agent-runtime/agent/tool"
)

// Server 把本地 tool.Registry 暴露为 MCP stdio 服务端。
// stdout 只允许写 JSON-RPC；日志一律走 stderr，避免污染协议流。
type Server struct {
	Registry *tool.Registry
	Name     string
	Version  string
}

// NewServer 构造一个 MCP 服务端；Registry 为空时使用 calculate/current_time。
func NewServer(reg *tool.Registry) *Server {
	if reg == nil {
		reg = tool.DefaultRegistry()
	}
	return &Server{Registry: reg, Name: "agent-runtime-mcp", Version: "0.1.0"}
}

// ToolTimeout 限定单次 tools/call 的执行时长。客户端工具卡死时若没有该兜底，
// 会永久占用服务端（-mcp-server 曾整体使用 context.Background()）。
// 是变量而非常量：测试用短窗口验证兜底；<=0 表示关闭。生产默认 60s。
var ToolTimeout = 60 * time.Second

// registry 返回可用注册表；零值 Server（未走 NewServer）回落到默认工具集，
// 避免 s.Registry 为 nil 时 Specs/Get 解引用 panic。
func (s *Server) registry() *tool.Registry {
	if s.Registry != nil {
		return s.Registry
	}
	return tool.DefaultRegistry()
}

// Serve 在给定流上跑 stdio 协议循环，直到输入 EOF 或 ctx 取消。
func (s *Server) Serve(ctx context.Context, in io.Reader, out io.Writer) error {
	sc := bufio.NewScanner(in)
	// MCP 工具参数可能较大；默认 64KB 会在长 schema/大参数时静默截断。
	sc.Buffer(make([]byte, 64*1024), 10*1024*1024)
	enc := json.NewEncoder(out)
	enc.SetEscapeHTML(false)

	for sc.Scan() {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}
		line := sc.Bytes()
		if len(line) == 0 {
			continue
		}
		var req rpcRequest
		if err := json.Unmarshal(line, &req); err != nil {
			if err := enc.Encode(protocolError(nil, codeParseError, "parse error")); err != nil {
				return err
			}
			continue
		}
		// 通知没有 id：initialized / cancelled 只需消费，不回包。
		if len(req.ID) == 0 {
			continue
		}
		resp := s.handle(ctx, req)
		if err := enc.Encode(resp); err != nil {
			return err
		}
	}
	if err := sc.Err(); err != nil {
		return fmt.Errorf("mcp: read stdin: %w", err)
	}
	return nil
}

func (s *Server) handle(ctx context.Context, req rpcRequest) rpcResponse {
	switch req.Method {
	case "initialize":
		return s.initialize(req)
	case "ping":
		return rpcResponse{JSONRPC: "2.0", ID: reqID(req.ID), Result: map[string]any{}}
	case "tools/list":
		return s.listTools(req)
	case "tools/call":
		return s.callTool(ctx, req)
	default:
		return protocolError(req.ID, codeMethodNotFound, "method not found: "+req.Method)
	}
}

func (s *Server) initialize(req rpcRequest) rpcResponse {
	var p struct {
		ProtocolVersion string `json:"protocolVersion"`
	}
	// 不因客户端版本不同直接失败：服务端返回自己支持的版本，由客户端决定是否兼容。
	_ = json.Unmarshal(req.Params, &p)
	return rpcResponse{
		JSONRPC: "2.0",
		ID:      reqID(req.ID),
		Result: map[string]any{
			"protocolVersion": ProtocolVersion,
			"capabilities":    map[string]any{"tools": map[string]any{"listChanged": false}},
			"serverInfo":      map[string]any{"name": s.Name, "version": s.Version},
		},
	}
}

func (s *Server) listTools(req rpcRequest) rpcResponse {
	specs := s.registry().Specs()
	tools := make([]ToolInfo, 0, len(specs))
	for _, spec := range specs {
		schema := spec.Function.Parameters
		if schema == nil {
			schema = map[string]any{"type": "object", "properties": map[string]any{}}
		}
		tools = append(tools, ToolInfo{
			Name:        spec.Function.Name,
			Description: spec.Function.Description,
			InputSchema: schema,
		})
	}
	return rpcResponse{JSONRPC: "2.0", ID: reqID(req.ID), Result: map[string]any{"tools": tools}}
}

func (s *Server) callTool(ctx context.Context, req rpcRequest) rpcResponse {
	var p struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	}
	if err := json.Unmarshal(req.Params, &p); err != nil {
		return invalidParams(req.ID, err)
	}
	if p.Name == "" {
		return invalidParams(req.ID, errors.New("tool name is required"))
	}
	t, ok := s.registry().Get(p.Name)
	if !ok {
		// 未知工具属于协议错误；工具执行失败属于 result.isError。
		return protocolError(req.ID, codeInvalidParams, "unknown tool: "+p.Name)
	}
	args := p.Arguments
	if len(args) == 0 {
		args = json.RawMessage(`{}`)
	}
	execCtx := ctx
	if ToolTimeout > 0 {
		var cancel context.CancelFunc
		execCtx, cancel = context.WithTimeout(ctx, ToolTimeout)
		defer cancel()
	}
	text, err := t.Execute(execCtx, args)
	if err != nil {
		slog.Warn("mcp: tool execution failed", "tool", p.Name, "error", err)
		return rpcResponse{JSONRPC: "2.0", ID: reqID(req.ID), Result: toolResult(err.Error(), true)}
	}
	return rpcResponse{JSONRPC: "2.0", ID: reqID(req.ID), Result: toolResult(text, false)}
}
