package config

import (
	"reflect"
	"strings"
	"testing"
)

// TestLoad_GovernanceFromFile 验证三个治理键从扁平文件解析（ADR-0022 决策 6）。
func TestLoad_GovernanceFromFile(t *testing.T) {
	isolateEnv(t)
	p := writeCfg(t, "max_task_tokens: 1000\nmax_tool_calls: 3\ntool_allowlist: \"calculate, search_docs ,, current_time\"\n")

	cfg, err := Load(p)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.MaxTaskTokens != 1000 || cfg.MaxToolCalls != 3 {
		t.Fatalf("governance ints = %d/%d, want 1000/3", cfg.MaxTaskTokens, cfg.MaxToolCalls)
	}
	want := []string{"calculate", "search_docs", "current_time"}
	if got := cfg.AllowedTools(); !reflect.DeepEqual(got, want) {
		t.Fatalf("AllowedTools() = %v, want %v", got, want)
	}
}

// TestLoad_GovernanceEnvOverrides 验证环境变量优先于文件。
func TestLoad_GovernanceEnvOverrides(t *testing.T) {
	isolateEnv(t)
	t.Setenv("MAX_TASK_TOKENS", "42")
	t.Setenv("MAX_TOOL_CALLS", "7")
	t.Setenv("TOOL_ALLOWLIST", "calculate")
	p := writeCfg(t, "max_task_tokens: 1000\nmax_tool_calls: 3\ntool_allowlist: \"search_docs\"\n")

	cfg, err := Load(p)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.MaxTaskTokens != 42 || cfg.MaxToolCalls != 7 || cfg.ToolAllowlist != "calculate" {
		t.Fatalf("env should win, got %+v", cfg)
	}
}

// TestLoad_GovernanceNegativeRejected 验证负值启动失败，不静默纠正。
func TestLoad_GovernanceNegativeRejected(t *testing.T) {
	isolateEnv(t)
	cases := []string{
		"max_task_tokens: -1\n",
		"max_tool_calls: -1\n",
	}
	for _, c := range cases {
		if _, err := Load(writeCfg(t, c)); err == nil || !strings.Contains(err.Error(), "不能为负") {
			t.Errorf("config %q should be rejected, got err=%v", c, err)
		}
	}

	t.Setenv("MAX_TASK_TOKENS", "-5")
	if _, err := Load(writeCfg(t, "")); err == nil || !strings.Contains(err.Error(), "cannot be negative") {
		t.Errorf("negative env should be rejected, got err=%v", err)
	}
}

// TestConfig_AllowedToolsEmpty 验证空白名单返回 nil（= 不启用）。
func TestConfig_AllowedToolsEmpty(t *testing.T) {
	for _, raw := range []string{"", "   ", " , , "} {
		if got := (Config{ToolAllowlist: raw}).AllowedTools(); got != nil {
			t.Errorf("AllowedTools(%q) = %v, want nil", raw, got)
		}
	}
}

// TestLoad_OTelConfig 覆盖端点/服务名/采样率三键与显式 0 采样（ADR-0023）。
func TestLoad_OTelConfig(t *testing.T) {
	isolateEnv(t)
	cfg, err := Load(writeCfg(t, "otel_endpoint: \"http://127.0.0.1:4318\"\notel_service_name: \"agent-test\"\notel_sample_ratio: 0.25\n"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.OTelEndpoint != "http://127.0.0.1:4318" || cfg.OTelServiceName != "agent-test" || cfg.OTelSampleRatio != 0.25 {
		t.Fatalf("otel config mismatch: %+v", cfg)
	}

	// 显式 0 是合法值（不采样），不能被默认值覆盖。
	cfg, err = Load(writeCfg(t, "otel_sample_ratio: 0\n"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.OTelSampleRatio != 0 || !cfg.otelSampleSet {
		t.Fatalf("explicit zero ratio lost: %+v", cfg)
	}

	// 未配置时默认 1.0。
	cfg, err = Load(writeCfg(t, ""))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.OTelSampleRatio != 1 {
		t.Fatalf("default ratio = %v, want 1", cfg.OTelSampleRatio)
	}
}

func TestLoad_OTelSampleRatioInvalid(t *testing.T) {
	isolateEnv(t)
	for _, content := range []string{"otel_sample_ratio: 1.5\n", "otel_sample_ratio: -0.1\n", "otel_sample_ratio: abc\n"} {
		if _, err := Load(writeCfg(t, content)); err == nil {
			t.Errorf("config %q should be rejected", content)
		}
	}
	t.Setenv("OTEL_SAMPLE_RATIO", "2")
	if _, err := Load(writeCfg(t, "")); err == nil {
		t.Error("env ratio 2 should be rejected")
	}
}
