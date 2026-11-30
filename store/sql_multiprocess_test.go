package store

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const claimHelperEnv = "AGENT_RUNTIME_CLAIM_HELPER"

// TestClaimNextHelper 是子进程入口：只在环境变量下运行，抢占到队列空为止。
func TestClaimNextHelper(t *testing.T) {
	if os.Getenv(claimHelperEnv) != "1" {
		t.Skip("helper process only")
	}
	path := os.Getenv("AGENT_RUNTIME_CLAIM_DB")
	s, err := NewSQLStore(path)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer s.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for {
		task, err := s.ClaimNext(ctx)
		if errors.Is(err, ErrNoTaskAvailable) {
			return
		}
		if err != nil {
			t.Fatalf("claim: %v", err)
		}
		fmt.Println("CLAIMED:" + task.ID)
	}
}

// TestSQLStore_ClaimNext_MultiProcess 真开多个进程争抢同一 SQLite 队列：
// 任何任务只能被一个进程抢到，且进程数 > 1 时不能因竞争空转提前退出。
func TestSQLStore_ClaimNext_MultiProcess(t *testing.T) {
	if os.Getenv(claimHelperEnv) == "1" {
		t.Skip("parent test only")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "tasks.db")
	s, err := NewSQLStore(path)
	if err != nil {
		t.Fatal(err)
	}
	const total = 40
	for i := 0; i < total; i++ {
		if id := s.Create(fmt.Sprintf("task-%d", i)); id == "" {
			t.Fatal("create failed")
		}
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	const procs = 4
	outputs := make([]string, procs)
	errs := make([]error, procs)
	done := make(chan int, procs)
	for i := 0; i < procs; i++ {
		go func(i int) {
			cmd := exec.Command(os.Args[0], "-test.run=^TestClaimNextHelper$")
			cmd.Env = append(os.Environ(), claimHelperEnv+"=1", "AGENT_RUNTIME_CLAIM_DB="+path)
			out, err := cmd.CombinedOutput()
			outputs[i], errs[i] = string(out), err
			done <- i
		}(i)
	}
	for i := 0; i < procs; i++ {
		<-done
	}
	for i, err := range errs {
		if err != nil {
			t.Fatalf("helper %d failed: %v\n%s", i, err, outputs[i])
		}
	}

	seen := map[string]bool{}
	for _, out := range outputs {
		sc := bufio.NewScanner(strings.NewReader(out))
		for sc.Scan() {
			line := strings.TrimSpace(sc.Text())
			if !strings.HasPrefix(line, "CLAIMED:") {
				continue
			}
			id := strings.TrimPrefix(line, "CLAIMED:")
			if seen[id] {
				t.Errorf("duplicate claim: %s", id)
			}
			seen[id] = true
		}
	}
	if len(seen) != total {
		t.Fatalf("claimed %d tasks, want %d（竞争空转导致漏抢）", len(seen), total)
	}

	check, err := NewSQLStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer check.Close()
	pending, err := check.PendingCount(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if pending != 0 {
		t.Fatalf("pending after multi-process drain = %d, want 0", pending)
	}
}
