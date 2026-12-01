package worker

// 装配期工具查询独立成文件：pool.go 已贴近 400 行硬上限（架构门禁），
// 而「先问后注册」的判重需求与调度核心无耦合，放这里不必再挤 pool.go。

// HasTool 报告池内是否已注册同名工具。
//
// 装配层（main 的 -mcp-upstream）用它判重：工具白名单按名字放行，
// 外部工具静默覆盖内置实现会绕过白名单（ADR-0026）。
func (p *Pool) HasTool(name string) bool {
	_, ok := p.tools.Get(name)
	return ok
}
