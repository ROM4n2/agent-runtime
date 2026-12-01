package config

import "strings"

// ApprovalTools 把逗号分隔的强制审批工具名拆成去空白、去空项的切片。
// 空串返回 nil（= 不强制审批），与 AllowedTools 的零值语义保持一致。
//
// 单独成文件而非并入 config.go 的理由：config.go 已接近 400 行架构门禁，
// 而「逗号分隔扁平字符串 → 切片」是与装配无关的纯解析逻辑，可正交拆分。
func (c Config) ApprovalTools() []string {
	return splitCSV(c.ApprovalRequiredTools)
}

// splitCSV 是 AllowedTools / ApprovalTools 共用的逗号拆分口径：
// 去空白、丢空项，全空返回 nil。两处若各写一份，运维很容易发现
// 「白名单配得动、审批名单配不动」这类口径漂移。
func splitCSV(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if name := strings.TrimSpace(p); name != "" {
			out = append(out, name)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}
