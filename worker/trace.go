package worker

// 本文件承载任务 Trace 的登记与读取入口（原属 pool.go）。
// 拆出的直接原因：pool.go 已贴近 400 行架构门禁，而 P13 还要往调度核心加
// 断点与审批字段；这些都是「读侧」访问器，与调度正确性无耦合，
// 与本仓既有的 worker/session.go、worker/metrics.go 同一拆分手法。

import "agent-runtime/agent"

// registerTrace 登记任务的 TraceBuffer，并按 maxTraces 做 FIFO 淘汰。
// 淘汰是必需的：traces 是常驻 map，不设上限就是一条随任务量线性增长的内存泄漏。
func (p *Pool) registerTrace(id string, tb *agent.TraceBuffer) {
	p.tracesMu.Lock()
	defer p.tracesMu.Unlock()

	if p.maxTraces > 0 && len(p.traces) >= p.maxTraces && len(p.traceOrder) > 0 {
		oldest := p.traceOrder[0]
		p.traceOrder = p.traceOrder[1:]
		delete(p.traces, oldest)
	}
	p.traces[id] = tb
	p.traceOrder = append(p.traceOrder, id)
}

// Trace 返回指定任务已记录的步骤快照。若任务不存在或尚未记录 trace，返回 nil。
func (p *Pool) Trace(id string) []agent.TraceStep {
	p.tracesMu.Lock()
	defer p.tracesMu.Unlock()

	tb, ok := p.traces[id]
	if !ok || tb == nil {
		return nil
	}
	return tb.Snapshot()
}

// Subscribe 订阅指定任务的增量 TraceStep（供 SSE 流式推送）。
// 返回当前快照、增量通道、退订函数与是否命中；任务尚未被 worker 领单时 ok=false，
// 调用方可退化为轮询等待任务进入 running。
func (p *Pool) Subscribe(id string) (snapshot []agent.TraceStep, events <-chan agent.TraceStep, cancel func(), ok bool) {
	p.tracesMu.Lock()
	tb := p.traces[id]
	p.tracesMu.Unlock()

	if tb == nil {
		return nil, nil, func() {}, false
	}
	snapshot, events, cancel = tb.Subscribe()
	return snapshot, events, cancel, true
}

// SubscribeEvents 订阅指定任务的步骤快照与后续实时事件流（含逐字增量文本与步骤记录）。
// 供 SSE 端点推送 event: delta 与 event: step。任务未领单时 ok=false。
func (p *Pool) SubscribeEvents(id string) (snapshot []agent.TraceStep, events <-chan agent.TraceEvent, cancel func(), ok bool) {
	p.tracesMu.Lock()
	tb := p.traces[id]
	p.tracesMu.Unlock()

	if tb == nil {
		return nil, nil, func() {}, false
	}
	snapshot, events, cancel = tb.SubscribeEvents()
	return snapshot, events, cancel, true
}
