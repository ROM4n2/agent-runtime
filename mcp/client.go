package mcp

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"agent-runtime/agent/tool"
	"agent-runtime/llm"
)

// Client 通过 stdio 连接一个外部 MCP Server，并把远端工具包装成本地 tool.Tool。
// 请求串行化：ReAct 引擎本身顺序执行工具，串行能避免写并发与响应错配；
// 若未来要并发，可把 reqMu 换成按 id 的等待队列。
type Client struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	stdout io.ReadCloser

	reqMu   sync.Mutex // 一次只发一个请求并等到响应
	pending map[string]chan rpcResponse
	pendMu  sync.Mutex
	nextID  atomic.Int64

	closeOnce  sync.Once
	closedOnce sync.Once
	closed     chan struct{}
	errMu      sync.Mutex
	err        error

	tools []ToolInfo
}

// HandshakeTimeout 限定 initialize / notifications/initialized / tools/list 三帧的总时长。
// 上游进程活着却不回帧是最常见的挂死形态（等认证、协议版本不匹配）。
// 是变量而非常量：测试用短窗口验证 fail-fast，生产默认 10s。
var HandshakeTimeout = 10 * time.Second

// Start 启动子进程并完成后 initialize 握手与 tools/list 发现。
func Start(ctx context.Context, command string, args ...string) (*Client, error) {
	return StartWithStderr(ctx, io.Discard, command, args...)
}

// StartWithStderr 允许调用方把子进程 stderr 接到自己的日志流。
func StartWithStderr(ctx context.Context, stderr io.Writer, command string, args ...string) (*Client, error) {
	if command == "" {
		return nil, errors.New("mcp: command is required")
	}
	cmd := exec.CommandContext(ctx, command, args...)
	cmd.Stderr = stderr
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("mcp: stdin pipe: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("mcp: stdout pipe: %w", err)
	}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("mcp: start %q: %w", command, err)
	}
	c := &Client{
		cmd:     cmd,
		stdin:   stdin,
		stdout:  stdout,
		pending: make(map[string]chan rpcResponse),
		closed:  make(chan struct{}),
	}
	go c.readLoop()

	// 握手整体限时。exec.CommandContext 绑的是调用方 ctx（其存活期就是子进程寿命），
	// 因此不能对调用方 ctx 就地 cancel/加 deadline；这里另起一个只覆盖握手阶段的 ctx：
	// 上游起得来却不回 initialize（等认证、协议不匹配）时，进程必须在有限时间内失败退出，
	// 否则服务会在观测/HTTP 起来之前无限挂死，且没有日志与健康端点。
	hsCtx, cancelHandshake := context.WithTimeout(ctx, HandshakeTimeout)
	defer cancelHandshake()

	initParams := map[string]any{
		"protocolVersion": ProtocolVersion,
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": "agent-runtime", "version": "0.1.0"},
	}
	var initResp struct {
		ProtocolVersion string `json:"protocolVersion"`
	}
	if err := c.request(hsCtx, "initialize", initParams, &initResp); err != nil {
		_ = c.Close()
		return nil, fmt.Errorf("mcp: initialize: %w", err)
	}
	if initResp.ProtocolVersion == "" {
		_ = c.Close()
		return nil, errors.New("mcp: initialize response missing protocolVersion")
	}
	if err := c.notify(hsCtx, "notifications/initialized", nil); err != nil {
		_ = c.Close()
		return nil, fmt.Errorf("mcp: initialized notification: %w", err)
	}
	var list struct {
		Tools []ToolInfo `json:"tools"`
	}
	if err := c.request(hsCtx, "tools/list", map[string]any{}, &list); err != nil {
		_ = c.Close()
		return nil, fmt.Errorf("mcp: tools/list: %w", err)
	}
	c.tools = list.Tools
	return c, nil
}

// Tools 返回远端工具的本地包装；每次调用重新构造，避免调用方修改缓存。
func (c *Client) Tools() []tool.Tool {
	out := make([]tool.Tool, 0, len(c.tools))
	for _, info := range c.tools {
		out = append(out, remoteTool{client: c, info: info})
	}
	return out
}

// ToolInfos 返回 tools/list 的原始描述，供诊断/报表使用。
func (c *Client) ToolInfos() []ToolInfo {
	out := make([]ToolInfo, len(c.tools))
	copy(out, c.tools)
	return out
}

// Call 执行一次 tools/call；MCP 的 isError=true 转成本地 error，
// 让 agent 的 TerminalClassifier / 自纠逻辑与本地工具语义一致。
func (c *Client) Call(ctx context.Context, name string, args json.RawMessage) (string, error) {
	if len(args) == 0 {
		args = json.RawMessage(`{}`)
	}
	var params any
	if err := json.Unmarshal(args, &params); err != nil {
		return "", fmt.Errorf("mcp: invalid arguments for %s: %w", name, err)
	}
	var result callResult
	if err := c.request(ctx, "tools/call", map[string]any{"name": name, "arguments": params}, &result); err != nil {
		return "", err
	}
	text := joinText(result.Content)
	if result.IsError {
		if text == "" {
			text = "tool reported an error"
		}
		return "", fmt.Errorf("mcp tool %s: %s", name, text)
	}
	return text, nil
}

// Close 先关 stdin 让服务端正常退出，超时再 kill，避免测试/进程泄漏。
func (c *Client) Close() error {
	var err error
	c.closeOnce.Do(func() {
		c.signalClosed()
		if c.stdin != nil {
			_ = c.stdin.Close()
		}
		if c.cmd != nil && c.cmd.Process != nil {
			done := make(chan error, 1)
			go func() { done <- c.cmd.Wait() }()
			select {
			case err = <-done:
			case <-time.After(2 * time.Second):
				_ = c.cmd.Process.Kill()
				err = <-done
			}
		}
	})
	return err
}

func (c *Client) request(ctx context.Context, method string, params any, out any) error {
	c.reqMu.Lock()
	defer c.reqMu.Unlock()

	id := c.nextID.Add(1)
	key := strconv.FormatInt(id, 10)
	ch := make(chan rpcResponse, 1)
	c.pendMu.Lock()
	c.pending[key] = ch
	c.pendMu.Unlock()
	defer func() {
		c.pendMu.Lock()
		delete(c.pending, key)
		c.pendMu.Unlock()
	}()

	msg := map[string]any{"jsonrpc": "2.0", "id": id, "method": method}
	if params != nil {
		msg["params"] = params
	}
	raw, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	if _, err := c.stdin.Write(append(raw, '\n')); err != nil {
		return fmt.Errorf("mcp: write %s: %w", method, err)
	}

	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-c.closed:
		return c.lastErr()
	case resp := <-ch:
		if resp.Error != nil {
			return fmt.Errorf("mcp: %s: json-rpc %d: %s", method, resp.Error.Code, resp.Error.Message)
		}
		if out == nil {
			return nil
		}
		b, err := json.Marshal(resp.Result)
		if err != nil {
			return err
		}
		if err := json.Unmarshal(b, out); err != nil {
			return fmt.Errorf("mcp: decode %s result: %w", method, err)
		}
		return nil
	}
}

func (c *Client) notify(ctx context.Context, method string, params any) error {
	msg := map[string]any{"jsonrpc": "2.0", "method": method}
	if params != nil {
		msg["params"] = params
	}
	raw, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-c.closed:
		return c.lastErr()
	default:
	}
	_, err = c.stdin.Write(append(raw, '\n'))
	return err
}

func (c *Client) readLoop() {
	sc := bufio.NewScanner(c.stdout)
	sc.Buffer(make([]byte, 64*1024), 10*1024*1024)
	for sc.Scan() {
		var resp rpcResponse
		if err := json.Unmarshal(sc.Bytes(), &resp); err != nil {
			c.setErr(fmt.Errorf("mcp: malformed stdout: %w", err))
			return
		}
		if len(resp.ID) == 0 {
			continue // 服务端主动通知：当前子集不消费，但绝不能当作响应。
		}
		key := string(resp.ID)
		c.pendMu.Lock()
		ch := c.pending[key]
		c.pendMu.Unlock()
		if ch != nil {
			ch <- resp
		}
	}
	if err := sc.Err(); err != nil {
		c.setErr(fmt.Errorf("mcp: read stdout: %w", err))
		c.signalClosed()
		return
	}
	c.setErr(io.EOF)
	c.signalClosed()
}

func (c *Client) signalClosed() { c.closedOnce.Do(func() { close(c.closed) }) }

func (c *Client) setErr(err error) {
	c.errMu.Lock()
	if c.err == nil {
		c.err = err
	}
	c.errMu.Unlock()
}

func (c *Client) lastErr() error {
	c.errMu.Lock()
	defer c.errMu.Unlock()
	if c.err == nil {
		return errors.New("mcp: client closed")
	}
	return c.err
}

func joinText(content []textContent) string {
	out := ""
	for _, item := range content {
		if item.Text != "" {
			out += item.Text
		}
	}
	return out
}

type remoteTool struct {
	client *Client
	info   ToolInfo
}

func (t remoteTool) Spec() llm.Tool {
	return llm.Tool{Type: "function", Function: llm.FunctionSpec{
		Name:        t.info.Name,
		Description: t.info.Description,
		Parameters:  t.info.InputSchema,
	}}
}

func (t remoteTool) Execute(ctx context.Context, args json.RawMessage) (string, error) {
	return t.client.Call(ctx, t.info.Name, args)
}

var _ tool.Tool = remoteTool{}
