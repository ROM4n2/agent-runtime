package mcp

import "fmt"

// SplitCommandLine 把 -mcp-upstream 的命令行拆成可执行文件与参数。
// 只把单/双引号当作分组符；反斜杠按字面量保留——Windows 路径（如 C:\tools\my app\node.exe）
// 依赖这一点，按 POSIX 转义会把路径拆坏。未闭合引号视为启动错误，由调用方显式失败。
func SplitCommandLine(line string) ([]string, error) {
	var (
		out      []string
		cur      []rune
		inSingle bool
		inDouble bool
		has      bool // 当前是否已开始一个 token（用于区分空串参数 "" 与无 token）
	)
	flush := func() {
		if has {
			out = append(out, string(cur))
			cur = cur[:0]
			has = false
		}
	}
	for _, r := range line {
		switch {
		case inSingle:
			if r == '\'' {
				inSingle = false
			} else {
				cur = append(cur, r)
			}
		case inDouble:
			if r == '"' {
				inDouble = false
			} else {
				cur = append(cur, r)
			}
		case r == '\'':
			inSingle = true
			has = true
		case r == '"':
			inDouble = true
			has = true
		case r == ' ' || r == '\t' || r == '\n' || r == '\r':
			flush()
		default:
			cur = append(cur, r)
			has = true
		}
	}
	if inSingle || inDouble {
		return nil, fmt.Errorf("mcp: unterminated quote in command %q", line)
	}
	flush()
	if out == nil {
		out = []string{}
	}
	return out, nil
}
