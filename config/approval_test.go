package config

// 本文件覆盖 P13 新增扁平配置项 approval_required_tools（ADR-0027 决策 2）。
// 配置错误的代价是「高危工具静默不审批」，因此加载路径与解析口径都必须逐个钉死。

import (
	"os"
	"path/filepath"
	"testing"
)

func TestApprovalTools_ParsesCSV(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want []string
	}{
		{"empty", "", nil},
		{"spaces only", "   ", nil},
		{"single", "write_action", []string{"write_action"}},
		{"with blanks", " write_action , ,charge_card ", []string{"write_action", "charge_card"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := Config{ApprovalRequiredTools: tc.raw}.ApprovalTools()
			if len(got) != len(tc.want) {
				t.Fatalf("ApprovalTools(%q) = %v, want %v", tc.raw, got, tc.want)
			}
			for i := range got {
				if got[i] != tc.want[i] {
					t.Fatalf("ApprovalTools(%q)[%d] = %q, want %q", tc.raw, i, got[i], tc.want[i])
				}
			}
		})
	}
}

func TestLoad_ApprovalRequiredToolsFromFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte("approval_required_tools: \"write_action,search_docs\"\n"), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	got := cfg.ApprovalTools()
	if len(got) != 2 || got[0] != "write_action" || got[1] != "search_docs" {
		t.Fatalf("ApprovalTools = %v, want [write_action search_docs]", got)
	}
}

func TestLoad_ApprovalRequiredToolsEnvOverridesFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte("approval_required_tools: \"from_file\"\n"), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	t.Setenv("APPROVAL_REQUIRED_TOOLS", "from_env,second")
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	got := cfg.ApprovalTools()
	if len(got) != 2 || got[0] != "from_env" || got[1] != "second" {
		t.Fatalf("ApprovalTools = %v, want [from_env second]", got)
	}
}

// TestLoad_ApprovalEmptyByDefault 锁死默认值：未配置时不得强制任何工具审批，
// 否则升级到 P13 会让所有既有部署的工具调用突然挂起。
func TestLoad_ApprovalEmptyByDefault(t *testing.T) {
	cfg, err := Load(filepath.Join(t.TempDir(), "absent.yaml"))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if tools := cfg.ApprovalTools(); tools != nil {
		t.Fatalf("default ApprovalTools = %v, want nil", tools)
	}
}
