package config

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"strings"
)

// LoadDotEnv 读取 path 指向的 .env 文件，把 KEY=VALUE 注入当前进程环境。
//
// 语义（与主流 dotenv 实现保持一致的最小集）：
//   - 只填充「当前进程尚未设置」的变量：真实环境变量优先级最高；
//   - 支持空行、# 注释、export 前缀、单/双引号与双引号内的 \n \r \t \" \\；
//   - 不展开 ${VAR}，不做跨行值；语法错误整体失败，不留下半份环境；
//   - 文件不存在返回 (false, nil)，纯环境变量/config.yaml 用法不受影响。
func LoadDotEnv(path string) (bool, error) {
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer f.Close()

	type pair struct{ key, val string }
	var pairs []pair

	scanner := bufio.NewScanner(f)
	lineNo := 0
	for scanner.Scan() {
		lineNo++
		line := strings.TrimSpace(scanner.Text())
		if lineNo == 1 {
			line = strings.TrimPrefix(line, "\ufeff") // Windows 记事本 BOM
		}
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		line = strings.TrimSpace(strings.TrimPrefix(line, "export "))
		key, raw, ok := strings.Cut(line, "=")
		if !ok {
			return false, fmt.Errorf("config: %s:%d: expected KEY=VALUE", path, lineNo)
		}
		key = strings.TrimSpace(key)
		if !validEnvKey(key) {
			return false, fmt.Errorf("config: %s:%d: invalid key %q", path, lineNo, key)
		}
		val, err := parseDotEnvValue(raw)
		if err != nil {
			return false, fmt.Errorf("config: %s:%d: %w", path, lineNo, err)
		}
		pairs = append(pairs, pair{key: key, val: val})
	}
	if err := scanner.Err(); err != nil {
		return false, err
	}

	// 先完整解析再写入：语法错误不会留下部分环境变量。
	for _, p := range pairs {
		if _, exists := os.LookupEnv(p.key); exists {
			continue
		}
		if err := os.Setenv(p.key, p.val); err != nil {
			return true, err
		}
	}
	return true, nil
}

func validEnvKey(key string) bool {
	if key == "" {
		return false
	}
	for i, r := range key {
		isAlpha := (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || r == '_'
		isDigit := r >= '0' && r <= '9'
		if i == 0 && !isAlpha {
			return false
		}
		if i > 0 && !isAlpha && !isDigit {
			return false
		}
	}
	return true
}

// parseDotEnvValue 处理值两侧空白、引号与行尾注释。
func parseDotEnvValue(raw string) (string, error) {
	v := strings.TrimSpace(raw)
	if v == "" {
		return "", nil
	}

	switch v[0] {
	case '"':
		end := -1
		escaped := false
		for i := 1; i < len(v); i++ {
			if escaped {
				escaped = false
				continue
			}
			if v[i] == '\\' {
				escaped = true
				continue
			}
			if v[i] == '"' {
				end = i
				break
			}
		}
		if end < 0 {
			return "", errors.New("unterminated double-quoted value")
		}
		if tail := strings.TrimSpace(v[end+1:]); tail != "" && !strings.HasPrefix(tail, "#") {
			return "", fmt.Errorf("unexpected trailing content %q after quoted value", tail)
		}
		return unescapeDouble(v[1:end]), nil
	case '\'':
		end := strings.IndexByte(v[1:], '\'')
		if end < 0 {
			return "", errors.New("unterminated single-quoted value")
		}
		end++ // 转到 v 的绝对下标
		if tail := strings.TrimSpace(v[end+1:]); tail != "" && !strings.HasPrefix(tail, "#") {
			return "", fmt.Errorf("unexpected trailing content %q after quoted value", tail)
		}
		return v[1:end], nil
	default:
		// 未加引号：仅把「空白 + #」视作行尾注释，保留 URL 中的 #fragment。
		for i := 1; i < len(v); i++ {
			if v[i] == '#' && (v[i-1] == ' ' || v[i-1] == '\t') {
				v = strings.TrimSpace(v[:i])
				break
			}
		}
		return v, nil
	}
}

func unescapeDouble(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		if s[i] != '\\' || i+1 >= len(s) {
			b.WriteByte(s[i])
			continue
		}
		i++
		switch s[i] {
		case 'n':
			b.WriteByte('\n')
		case 'r':
			b.WriteByte('\r')
		case 't':
			b.WriteByte('\t')
		case '"':
			b.WriteByte('"')
		case '\\':
			b.WriteByte('\\')
		default:
			b.WriteByte('\\')
			b.WriteByte(s[i])
		}
	}
	return b.String()
}
