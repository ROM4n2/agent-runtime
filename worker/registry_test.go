package worker

// 本文件锁定新增的装配期查询面 Pool.HasTool：main 的 -mcp-upstream 判重依赖它，
// 恒返回 false 的实现会让外部工具静默顶替内置实现（绕过按名放行的白名单）。

import (
	"testing"
	"time"
)

func TestPoolHasTool(t *testing.T) {
	p := NewPool(1, time.Second, &mockTaskStore{}, nil)

	if !p.HasTool("calculate") {
		t.Error("HasTool(calculate) = false, want true（DefaultRegistry 内置 calculate）")
	}
	if p.HasTool("search_docs") {
		t.Error("HasTool(search_docs) = true, want false（尚未 RegisterTool）")
	}

	p.RegisterTool(fakeSearchTool{})
	if !p.HasTool("search_docs") {
		t.Error("HasTool(search_docs) = false after RegisterTool, want true（状态必须随注册更新）")
	}
	if p.HasTool("fake_companion") {
		t.Error("HasTool(fake_companion) = true, want false（未注册的工具不得误判）")
	}
}
