// Package config 加载启动所需的敏感配置。
//
// 优先级：环境变量 > config.yaml > 零值。
// 配置文件可选：文件不存在时按"没配"处理，纯环境变量的用法不受影响。
package config

import (
	"bufio"
	"fmt"
	"os"
	"strconv"
	"strings"
)

// Config 是启动所需的外部配置。
type Config struct {
	DeepSeekAPIKey     string
	APIAuthKey         string
	DbPath             string // 非空则启用 SQLite 持久化（重启不丢），空则用内存存储
	TaskTimeoutSeconds int    // 单次任务 LLM 调用超时（秒），0 表示用默认 30s
	// 向量通道独立凭证：默认空 = 仅词法检索（lexical only，ADR-0017 决策 3）。
	EmbedBaseURL      string
	EmbedAPIKey       string
	EmbedModel        string
	EmbedDim          int    // 0 = 不建 vec0 表；>0 才启用混合召回；负值启动失败
	Model             string // LLM 模型名称，默认空串由装配层兜底 "deepseek-flash"
	MaxQueueSize      int    // 最大允许积压的任务数，超出回 503，默认 10000
	WorkerConcurrency int    // 默认 3；并发执行任务的 Worker 数量
	MaxContextTokens  int    // 默认 16000；多轮对话会话上下文安全 Token 预算
	// SessionHistoryLimit 默认 100；组装会话历史时拉取的最大消息条数（ADR-0021 决策 3）。
	SessionHistoryLimit int
	// PprofAddr 非空则在独立端口暴露 /debug/pprof（ADR-0021 决策 4）；空 = 不启用。
	PprofAddr string
	// TrustedProxies 是允许提供 X-Forwarded-For 的反代 IP/CIDR 列表（逗号分隔）。
	// 空 = 不信任任何代理头，限流按 RemoteAddr 计算。
	TrustedProxies string
	// 运行时治理（ADR-0022）：0 = 不限制；ToolAllowlist 为逗号分隔的工具名，
	// 空 = 全部允许。保存原始串而非切片，保持 Config 可比较（测试按值断言）。
	MaxTaskTokens int
	MaxToolCalls  int
	ToolAllowlist string
	// ApprovalRequiredTools 是强制人工审批的工具名（逗号分隔，ADR-0027）。空 = 不强制。
	ApprovalRequiredTools string

	// 可观测（ADR-0023）：Endpoint 空 = 关闭；SampleRatio 仅当显式配置时
	// 生效（0 是合法的「不采样」，因此不能把零值当未配置）。
	OTelEndpoint    string
	OTelServiceName string
	OTelSampleRatio float64
	otelSampleSet   bool
}

// AllowedTools 把逗号分隔白名单拆成去空白、去空项的切片。
// 空串返回 nil（= 不启用白名单），与 agent.Limits 的零值语义一致。
func (c Config) AllowedTools() []string {
	return splitCSV(c.ToolAllowlist)
}

// defaultPath 是约定俗成的配置文件位置，相对进程工作目录。
const defaultPath = "config.yaml"

// Load 读取配置文件，再用环境变量覆盖同名项。
func Load(path string) (Config, error) {
	if path == "" {
		path = defaultPath
	}
	fileCfg, err := loadFile(path)
	if err != nil {
		return Config{}, err
	}
	timeoutSec := fileCfg.TaskTimeoutSeconds
	if envTimeout := os.Getenv("TASK_TIMEOUT_SECONDS"); envTimeout != "" {
		v, err := strconv.Atoi(envTimeout)
		if err != nil {
			return Config{}, fmt.Errorf("config: invalid TASK_TIMEOUT_SECONDS %q: %w", envTimeout, err)
		}
		if v < 0 {
			return Config{}, fmt.Errorf("config: TASK_TIMEOUT_SECONDS cannot be negative: %d", v)
		}
		timeoutSec = v
	}
	embedDim := fileCfg.EmbedDim
	if envDim := os.Getenv("EMBED_DIM"); envDim != "" {
		v, err := strconv.Atoi(envDim)
		if err != nil {
			return Config{}, fmt.Errorf("config: invalid EMBED_DIM %q: %w", envDim, err)
		}
		if v < 0 {
			return Config{}, fmt.Errorf("config: EMBED_DIM cannot be negative: %d", v)
		}
		embedDim = v
	}
	maxQueueSize := fileCfg.MaxQueueSize
	if envQueue := os.Getenv("MAX_QUEUE_SIZE"); envQueue != "" {
		v, err := strconv.Atoi(envQueue)
		if err != nil {
			return Config{}, fmt.Errorf("config: invalid MAX_QUEUE_SIZE %q: %w", envQueue, err)
		}
		maxQueueSize = v
	}
	if maxQueueSize <= 0 {
		maxQueueSize = 10000
	}
	workerConcurrency := fileCfg.WorkerConcurrency
	if envWorker := os.Getenv("WORKER_CONCURRENCY"); envWorker != "" {
		v, err := strconv.Atoi(envWorker)
		if err != nil {
			return Config{}, fmt.Errorf("config: invalid WORKER_CONCURRENCY %q: %w", envWorker, err)
		}
		if v > 0 {
			workerConcurrency = v
		}
	}
	if workerConcurrency <= 0 {
		workerConcurrency = 3
	}
	maxContextTokens := fileCfg.MaxContextTokens
	if envTokens := os.Getenv("MAX_CONTEXT_TOKENS"); envTokens != "" {
		v, err := strconv.Atoi(envTokens)
		if err != nil {
			return Config{}, fmt.Errorf("config: invalid MAX_CONTEXT_TOKENS %q: %w", envTokens, err)
		}
		if v > 0 {
			maxContextTokens = v
		}
	}
	if maxContextTokens <= 0 {
		maxContextTokens = 16000
	}
	sessionHistoryLimit := fileCfg.SessionHistoryLimit
	if envHistory := os.Getenv("SESSION_HISTORY_LIMIT"); envHistory != "" {
		v, err := strconv.Atoi(envHistory)
		if err != nil {
			return Config{}, fmt.Errorf("config: invalid SESSION_HISTORY_LIMIT %q: %w", envHistory, err)
		}
		if v <= 0 {
			return Config{}, fmt.Errorf("config: SESSION_HISTORY_LIMIT must be positive: %d", v)
		}
		sessionHistoryLimit = v
	}
	if sessionHistoryLimit <= 0 {
		sessionHistoryLimit = 100
	}
	maxTaskTokens := fileCfg.MaxTaskTokens
	if envTokens := os.Getenv("MAX_TASK_TOKENS"); envTokens != "" {
		v, err := strconv.Atoi(envTokens)
		if err != nil {
			return Config{}, fmt.Errorf("config: invalid MAX_TASK_TOKENS %q: %w", envTokens, err)
		}
		if v < 0 {
			return Config{}, fmt.Errorf("config: MAX_TASK_TOKENS cannot be negative: %d", v)
		}
		maxTaskTokens = v
	}
	maxToolCalls := fileCfg.MaxToolCalls
	if envCalls := os.Getenv("MAX_TOOL_CALLS"); envCalls != "" {
		v, err := strconv.Atoi(envCalls)
		if err != nil {
			return Config{}, fmt.Errorf("config: invalid MAX_TOOL_CALLS %q: %w", envCalls, err)
		}
		if v < 0 {
			return Config{}, fmt.Errorf("config: MAX_TOOL_CALLS cannot be negative: %d", v)
		}
		maxToolCalls = v
	}
	otelRatio := fileCfg.OTelSampleRatio
	sampleSet := fileCfg.otelSampleSet
	if envRatio := os.Getenv("OTEL_SAMPLE_RATIO"); envRatio != "" {
		v, err := strconv.ParseFloat(envRatio, 64)
		if err != nil {
			return Config{}, fmt.Errorf("config: invalid OTEL_SAMPLE_RATIO %q: %w", envRatio, err)
		}
		otelRatio, sampleSet = v, true
	}
	if !sampleSet {
		otelRatio = 1.0 // ADR-0023 决策 5：默认全采样（演示/排障优先）
	}
	if otelRatio < 0 || otelRatio > 1 {
		return Config{}, fmt.Errorf("config: otel_sample_ratio must be in [0,1], got %v", otelRatio)
	}
	otelServiceName := firstNonEmpty(os.Getenv("OTEL_SERVICE_NAME"), fileCfg.OTelServiceName)
	if otelServiceName == "" {
		otelServiceName = "agent-runtime"
	}
	return Config{
		DeepSeekAPIKey:        firstNonEmpty(os.Getenv("DEEPSEEK_API_KEY"), fileCfg.DeepSeekAPIKey),
		APIAuthKey:            firstNonEmpty(os.Getenv("API_AUTH_KEY"), fileCfg.APIAuthKey),
		DbPath:                firstNonEmpty(os.Getenv("DB_PATH"), fileCfg.DbPath),
		TaskTimeoutSeconds:    timeoutSec,
		EmbedBaseURL:          firstNonEmpty(os.Getenv("EMBED_BASE_URL"), fileCfg.EmbedBaseURL),
		EmbedAPIKey:           firstNonEmpty(os.Getenv("EMBED_API_KEY"), fileCfg.EmbedAPIKey),
		EmbedModel:            firstNonEmpty(os.Getenv("EMBED_MODEL"), fileCfg.EmbedModel),
		EmbedDim:              embedDim,
		Model:                 firstNonEmpty(os.Getenv("MODEL"), fileCfg.Model),
		MaxQueueSize:          maxQueueSize,
		WorkerConcurrency:     workerConcurrency,
		MaxContextTokens:      maxContextTokens,
		SessionHistoryLimit:   sessionHistoryLimit,
		PprofAddr:             firstNonEmpty(os.Getenv("PPROF_ADDR"), fileCfg.PprofAddr),
		TrustedProxies:        firstNonEmpty(os.Getenv("TRUSTED_PROXIES"), fileCfg.TrustedProxies),
		MaxTaskTokens:         maxTaskTokens,
		MaxToolCalls:          maxToolCalls,
		ToolAllowlist:         firstNonEmpty(os.Getenv("TOOL_ALLOWLIST"), fileCfg.ToolAllowlist),
		ApprovalRequiredTools: firstNonEmpty(os.Getenv("APPROVAL_REQUIRED_TOOLS"), fileCfg.ApprovalRequiredTools),
		OTelEndpoint:          firstNonEmpty(os.Getenv("OTEL_ENDPOINT"), fileCfg.OTelEndpoint),
		OTelServiceName:       otelServiceName,
		OTelSampleRatio:       otelRatio,
		otelSampleSet:         sampleSet,
	}, nil
}

// firstNonEmpty 返回第一个非空值，用于实现"环境变量覆盖文件"。
func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

// loadFile 解析扁平配置文件。
//
// 支持范围只有这一个子集：每行一个 "key: value"，# 开头为注释，值可用引号包裹。
// 超出子集的内容（嵌套、列表、缺冒号的行）一律报错，不静默误解析。
// 配置解析出错比启动失败更难排查，宁可启动失败也要把错误说清楚。
func loadFile(path string) (Config, error) {
	var cfg Config

	f, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			// 配置文件是可选的，缺文件不是错误
			return cfg, nil
		}
		return cfg, fmt.Errorf("config: open %s: %w", path, err)
	}
	defer f.Close()

	sc := bufio.NewScanner(f)
	lineNo := 0
	for sc.Scan() {
		lineNo++
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, value, ok := strings.Cut(line, ":")
		if !ok {
			return cfg, fmt.Errorf("config: %s:%d 不是 key: value 格式：%q", path, lineNo, line)
		}
		key = strings.TrimSpace(key)
		value = unquote(strings.TrimSpace(value))

		switch key {
		case "deepseek_api_key":
			cfg.DeepSeekAPIKey = value
		case "api_auth_key":
			cfg.APIAuthKey = value
		case "db_path":
			cfg.DbPath = value
		case "task_timeout_seconds":
			n, err := strconv.Atoi(value)
			if err != nil {
				return cfg, fmt.Errorf("config: %s:%d task_timeout_seconds 必须是整数：%q", path, lineNo, value)
			}
			cfg.TaskTimeoutSeconds = n
		case "embed_base_url":
			cfg.EmbedBaseURL = value
		case "embed_api_key":
			cfg.EmbedAPIKey = value
		case "embed_model":
			cfg.EmbedModel = value
		case "embed_dim":
			n, err := strconv.Atoi(value)
			if err != nil {
				return cfg, fmt.Errorf("config: %s:%d embed_dim 必须是整数：%q", path, lineNo, value)
			}
			if n < 0 {
				return cfg, fmt.Errorf("config: %s:%d embed_dim 不能为负：%d", path, lineNo, n)
			}
			cfg.EmbedDim = n
		case "model":
			cfg.Model = value
		case "max_queue_size":
			n, err := strconv.Atoi(value)
			if err != nil {
				return cfg, fmt.Errorf("config: %s:%d max_queue_size 必须是整数：%q", path, lineNo, value)
			}
			cfg.MaxQueueSize = n
		case "worker_concurrency":
			n, err := strconv.Atoi(value)
			if err != nil {
				return cfg, fmt.Errorf("config: %s:%d worker_concurrency 必须是整数：%q", path, lineNo, value)
			}
			if n <= 0 {
				return cfg, fmt.Errorf("config: %s:%d worker_concurrency 必须大于 0：%d", path, lineNo, n)
			}
			cfg.WorkerConcurrency = n
		case "max_context_tokens":
			n, err := strconv.Atoi(value)
			if err != nil {
				return cfg, fmt.Errorf("config: %s:%d max_context_tokens 必须是整数：%q", path, lineNo, value)
			}
			if n <= 0 {
				return cfg, fmt.Errorf("config: %s:%d max_context_tokens 必须大于 0：%d", path, lineNo, n)
			}
			cfg.MaxContextTokens = n
		case "session_history_limit":
			n, err := strconv.Atoi(value)
			if err != nil {
				return cfg, fmt.Errorf("config: %s:%d session_history_limit 必须是整数：%q", path, lineNo, value)
			}
			if n <= 0 {
				return cfg, fmt.Errorf("config: %s:%d session_history_limit 必须大于 0：%d", path, lineNo, n)
			}
			cfg.SessionHistoryLimit = n
		case "pprof_addr":
			cfg.PprofAddr = value
		case "trusted_proxies":
			cfg.TrustedProxies = value
		case "max_task_tokens":
			n, err := strconv.Atoi(value)
			if err != nil {
				return cfg, fmt.Errorf("config: %s:%d max_task_tokens 必须是整数：%q", path, lineNo, value)
			}
			if n < 0 {
				return cfg, fmt.Errorf("config: %s:%d max_task_tokens 不能为负：%d", path, lineNo, n)
			}
			cfg.MaxTaskTokens = n
		case "max_tool_calls":
			n, err := strconv.Atoi(value)
			if err != nil {
				return cfg, fmt.Errorf("config: %s:%d max_tool_calls 必须是整数：%q", path, lineNo, value)
			}
			if n < 0 {
				return cfg, fmt.Errorf("config: %s:%d max_tool_calls 不能为负：%d", path, lineNo, n)
			}
			cfg.MaxToolCalls = n
		case "tool_allowlist":
			cfg.ToolAllowlist = value
		case "approval_required_tools":
			cfg.ApprovalRequiredTools = value
		case "otel_endpoint":
			cfg.OTelEndpoint = value
		case "otel_service_name":
			cfg.OTelServiceName = value
		case "otel_sample_ratio":
			v, err := strconv.ParseFloat(value, 64)
			if err != nil {
				return cfg, fmt.Errorf("config: %s:%d otel_sample_ratio 必须是小数：%q", path, lineNo, value)
			}
			if v < 0 || v > 1 {
				return cfg, fmt.Errorf("config: %s:%d otel_sample_ratio 必须在 [0,1]：%v", path, lineNo, v)
			}
			cfg.OTelSampleRatio = v
			cfg.otelSampleSet = true
		default:
			return cfg, fmt.Errorf("config: %s:%d 未知配置项 %q（只支持 deepseek_api_key、api_auth_key、db_path、task_timeout_seconds、embed_base_url、embed_api_key、embed_model、embed_dim、model、max_queue_size、worker_concurrency、max_context_tokens、session_history_limit、pprof_addr、max_task_tokens、max_tool_calls、tool_allowlist、approval_required_tools、otel_endpoint、otel_service_name、otel_sample_ratio）", path, lineNo, key)
		}
	}
	if err := sc.Err(); err != nil {
		return cfg, fmt.Errorf("config: read %s: %w", path, err)
	}
	return cfg, nil
}

// unquote 剥掉成对的首尾引号，让值里可以安全的以空格或 # 开头。
func unquote(s string) string {
	if len(s) >= 2 {
		if (s[0] == '"' && s[len(s)-1] == '"') || (s[0] == '\'' && s[len(s)-1] == '\'') {
			return s[1 : len(s)-1]
		}
	}
	return s
}
