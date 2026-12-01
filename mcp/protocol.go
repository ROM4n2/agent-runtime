// Package mcp 实现 Model Context Protocol 的最小 stdio 子集：
// JSON-RPC 2.0 的 initialize / tools/list / tools/call / ping 生命周期。
// 只依赖标准库，避免为了一个协议子集引入第三方 SDK 及其版本漂移。
package mcp

import (
	"encoding/json"
	"fmt"
)

// ProtocolVersion 是当前服务端声明支持的 MCP 协议版本。
const ProtocolVersion = "2025-06-18"

// rpcRequest 是客户端发来的 JSON-RPC 请求或通知。
// ID 为空表示通知（notification），按协议不返回响应。
type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

// rpcResponse 是服务端返回的 JSON-RPC 响应。
type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

// rpcError 是 JSON-RPC 协议错误；工具执行错误应走 result.isError，
// 而不是这里，否则客户端会把业务失败误判成协议故障。
type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    any    `json:"data,omitempty"`
}

const (
	codeParseError     = -32700
	codeInvalidRequest = -32600
	codeMethodNotFound = -32601
	codeInvalidParams  = -32602
)

func reqID(raw json.RawMessage) json.RawMessage {
	if len(raw) == 0 {
		return json.RawMessage("null")
	}
	return raw
}

// ToolInfo 是 tools/list 返回的 MCP 工具描述。
type ToolInfo struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	InputSchema any    `json:"inputSchema"`
}

type textContent struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type callResult struct {
	Content []textContent `json:"content"`
	IsError bool          `json:"isError,omitempty"`
}

func toolResult(text string, isError bool) callResult {
	return callResult{Content: []textContent{{Type: "text", Text: text}}, IsError: isError}
}

func protocolError(id json.RawMessage, code int, msg string) rpcResponse {
	return rpcResponse{
		JSONRPC: "2.0",
		ID:      reqID(id),
		Error:   &rpcError{Code: code, Message: msg},
	}
}

func invalidParams(id json.RawMessage, err error) rpcResponse {
	return protocolError(id, codeInvalidParams, fmt.Sprintf("invalid params: %v", err))
}
