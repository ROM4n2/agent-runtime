package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLoadDotEnv_ParsesAndDoesNotOverride(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, ".env")
	content := "\ufeff# comment\n" +
		"AGENT_RUNTIME_TEST_KEY_A=plain\n" +
		"export AGENT_RUNTIME_TEST_KEY_B=\"quoted value # not comment\"\n" +
		"AGENT_RUNTIME_TEST_KEY_C='single # literal'\n" +
		"AGENT_RUNTIME_TEST_KEY_D=with # trailing comment\n" +
		"AGENT_RUNTIME_TEST_KEY_E=\"line1\\nline2\"\n"
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}

	// 已存在的真实环境变量必须优先，且 .env 不得覆盖它。
	t.Setenv("AGENT_RUNTIME_TEST_KEY_A", "from-process")

	ok, err := LoadDotEnv(path)
	if err != nil {
		t.Fatalf("LoadDotEnv: %v", err)
	}
	if !ok {
		t.Fatal("LoadDotEnv returned false for existing file")
	}

	cases := map[string]string{
		"AGENT_RUNTIME_TEST_KEY_A": "from-process",
		"AGENT_RUNTIME_TEST_KEY_B": "quoted value # not comment",
		"AGENT_RUNTIME_TEST_KEY_C": "single # literal",
		"AGENT_RUNTIME_TEST_KEY_D": "with",
		"AGENT_RUNTIME_TEST_KEY_E": "line1\nline2",
	}
	for key, want := range cases {
		t.Cleanup(func() { _ = os.Unsetenv(key) })
		if got := os.Getenv(key); got != want {
			t.Errorf("%s = %q, want %q", key, got, want)
		}
	}
}

func TestLoadDotEnv_MissingFileIsNotError(t *testing.T) {
	ok, err := LoadDotEnv(filepath.Join(t.TempDir(), "absent.env"))
	if err != nil {
		t.Fatalf("missing file must not error: %v", err)
	}
	if ok {
		t.Fatal("missing file must return false")
	}
}

func TestLoadDotEnv_MalformedIsAtomic(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, ".env")
	content := "AGENT_RUNTIME_TEST_KEY_OK=1\nthis-is-not-an-assignment\n"
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Unsetenv("AGENT_RUNTIME_TEST_KEY_OK") })

	_, err := LoadDotEnv(path)
	if err == nil {
		t.Fatal("malformed line must fail")
	}
	if got := os.Getenv("AGENT_RUNTIME_TEST_KEY_OK"); got != "" {
		t.Fatalf("partial environment leaked: %q", got)
	}
	if !strings.Contains(err.Error(), "expected KEY=VALUE") {
		t.Fatalf("error should name the syntax problem: %v", err)
	}
}
