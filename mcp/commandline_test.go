package mcp

import "testing"

// TestSplitCommandLine 锁定 -mcp-upstream 的命令行解析契约：
// 空白分词、单/双引号分组并剥离、反斜杠按字面量（Windows 路径安全）、未闭合引号报错。
// 旧实现 strings.Fields 不认引号，含空格路径会被拆错——本用例是那条缺陷的回归锁。
func TestSplitCommandLine(t *testing.T) {
	cases := []struct {
		name    string
		in      string
		want    []string
		wantErr bool
	}{
		{"simple", "node server.js", []string{"node", "server.js"}, false},
		{"quoted path with spaces", "\"C:\\tools\\my app\\node.exe\" server.js", []string{"C:\\tools\\my app\\node.exe", "server.js"}, false},
		{"quoted arg", "node \"a b.js\"", []string{"node", "a b.js"}, false},
		{"single quotes", "node 'a b.js'", []string{"node", "a b.js"}, false},
		{"extra spaces", "  node   x  ", []string{"node", "x"}, false},
		{"empty", "", []string{}, false},
		{"empty quoted arg", "node \"\"", []string{"node", ""}, false},
		{"unterminated double", "node \"oops", nil, true},
		{"unterminated single", "node 'oops", nil, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := SplitCommandLine(c.in)
			if c.wantErr {
				if err == nil {
					t.Fatalf("want error for %q, got %#v", c.in, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error for %q: %v", c.in, err)
			}
			if len(got) != len(c.want) {
				t.Fatalf("len(got)=%d want %d: got %#v", len(got), len(c.want), got)
			}
			for i := range got {
				if got[i] != c.want[i] {
					t.Fatalf("arg[%d]=%q want %q (got %#v)", i, got[i], c.want[i], got)
				}
			}
		})
	}
}
