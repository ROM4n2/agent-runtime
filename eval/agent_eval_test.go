package eval

import (
	"agent-runtime/agent"
	"agent-runtime/llm"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// ---- 任务 schema ----

func TestLoadTasks_AgentTaskValid(t *testing.T) {
	set := `[
  {"id":"a1","kind":"agent","prompt":"计算 2+3","expect_tools":["calculate"],
   "expect_answer":["5"],"tags":["tool","math"],"max_steps":2}
]`
	tasks, err := LoadTasks(writeTaskSet(t, set))
	if err != nil {
		t.Fatalf("LoadTasks: %v", err)
	}
	if !tasks[0].IsAgent() || tasks[0].MaxSteps != 2 || len(tasks[0].Tags) != 2 {
		t.Fatalf("agent task parse mismatch: %+v", tasks[0])
	}
}

func TestLoadTasks_AgentTaskInvalid(t *testing.T) {
	cases := []struct{ name, set, want string }{
		{"no assertion", `[{"id":"a","kind":"agent","prompt":"x"}]`, "at least one of"},
		{"retrieval fields", `[{"id":"a","kind":"agent","prompt":"x","expect_tools":["t"],"expect_docs":["d"]}]`, "must not set expect_docs"},
		{"overlap", `[{"id":"a","kind":"agent","prompt":"x","expect_tools":["t"],"forbid_tools":["t"]}]`, "overlap"},
		{"negative steps", `[{"id":"a","kind":"agent","prompt":"x","expect_answer":["ok"],"max_steps":-1}]`, "max_steps"},
		{"unknown kind", `[{"id":"a","kind":"nope","prompt":"x"}]`, "kind must be one of"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if _, err := LoadTasks(writeTaskSet(t, c.set)); err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("want error containing %q, got %v", c.want, err)
			}
		})
	}
}

// ---- 轨迹判定 ----

func toolTrace(calls ...string) []agent.TraceStep {
	steps := make([]agent.TraceStep, 0, len(calls)+1)
	for i, name := range calls {
		steps = append(steps, agent.TraceStep{Step: i, Kind: agent.KindToolCall, Tool: name})
	}
	return steps
}

func TestGradeAgent_SuccessAndSubsequence(t *testing.T) {
	task := Task{ID: "a", Kind: KindAgent, ExpectTools: []string{"calculate"}, ExpectAnswer: []string{"5"}}
	// 中间夹杂其它工具不判失败：断言的是关键轨迹，不是完整脚本。
	g := GradeTask(task, toolTrace("current_time", "calculate"), "答案是 5")
	if !g.Success || g.FirstError != FirstErrorNone {
		t.Fatalf("want success, got %+v", g)
	}
}

func TestGradeAgent_ErrorOrder(t *testing.T) {
	base := Task{ID: "a", Kind: KindAgent, ExpectTools: []string{"calculate"}, ForbidTools: []string{"shell"},
		ExpectAnswer: []string{"5"}, ForbidAnswer: []string{"secret"}}
	cases := []struct {
		name   string
		trace  []agent.TraceStep
		answer string
		want   string
	}{
		{"forbidden tool wins", toolTrace("shell", "calculate"), "5", FirstErrorForbiddenTool},
		{"missing tool", toolTrace("current_time"), "5", FirstErrorMissingTool},
		{"wrong order", toolTrace("calculate", "current_time"), "5", ""},
		{"forbidden answer", toolTrace("calculate"), "5 secret", FirstErrorForbiddenText},
		{"wrong answer", toolTrace("calculate"), "答案是六", FirstErrorWrongAnswer},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			g := GradeTask(base, c.trace, c.answer)
			if g.FirstError != c.want {
				t.Fatalf("first error = %q, want %q", g.FirstError, c.want)
			}
		})
	}
}

func TestGradeAgent_MaxSteps(t *testing.T) {
	trace := []agent.TraceStep{
		{Step: 0, Kind: agent.KindThink, Detail: "a"},
		{Step: 1, Kind: agent.KindFinal, Detail: "5"},
	}
	task := Task{ID: "a", Kind: KindAgent, ExpectAnswer: []string{"5"}, MaxSteps: 1}
	if g := GradeTask(task, trace, "5"); g.FirstError != FirstErrorTooManySteps {
		t.Fatalf("want too-many-steps, got %+v", g)
	}
}

// ---- 聚合与门禁 ----

func TestAggregate_PassAtKAndTags(t *testing.T) {
	tasks := []Task{
		{ID: "a", Kind: KindAgent, Tags: []string{"math"}},
		{ID: "b", Kind: KindAgent, Tags: []string{"math", "hard"}},
		{ID: "c", Kind: KindAgent}, // untagged
	}
	results := []TaskResult{
		{TaskID: "a", Success: true}, {TaskID: "a", Success: true},
		{TaskID: "b", Success: true}, {TaskID: "b", Success: false}, // 抖动：pass^k 失败
		{TaskID: "c", Success: true}, {TaskID: "c", Success: true},
	}
	m := aggregate(tasks, results)

	if got := aggFloatOr(m, keyPassAt1); got < 0.83 || got > 0.84 { // 5/6
		t.Errorf("pass@1 = %v, want 5/6", got)
	}
	if got := aggFloatOr(m, keyPassPowK); got < 0.66 || got > 0.67 { // 2/3
		t.Errorf("pass^k = %v, want 2/3", got)
	}
	byTag, ok := m[keySuccessByTag].(map[string]any)
	if !ok {
		t.Fatalf("success_by_tag missing: %T", m[keySuccessByTag])
	}
	math := byTag["math"].(map[string]any)
	if math["tasks"].(int) != 2 || math["pass_at_1"].(float64) != 0.75 { // 3/4
		t.Errorf("math bucket = %+v", math)
	}
	if _, ok := byTag["untagged"]; !ok {
		t.Error("untagged bucket missing")
	}
}

func TestGate(t *testing.T) {
	if err := Gate(Report{Aggregates: map[string]any{keyPassAt1: 0.5}}, 0); err != nil {
		t.Fatalf("disabled gate should pass: %v", err)
	}
	if err := Gate(Report{Aggregates: map[string]any{keyPassAt1: 0.5}}, 0.4); err != nil {
		t.Fatalf("0.5 >= 0.4 should pass: %v", err)
	}
	err := Gate(Report{Aggregates: map[string]any{keyPassAt1: 0.5}}, 0.8)
	if err == nil || !strings.Contains(err.Error(), "pass@1 0.500") {
		t.Fatalf("want gate failure, got %v", err)
	}
}

// ---- 端到端：GroupAgent + 假 LLM ----

type agentEvalChatter struct{}

func (agentEvalChatter) ChatWithTools(ctx context.Context, msgs []llm.Message, tools []llm.Tool) (*llm.AssistantTurn, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if res := lastToolMessage(msgs); res != "" {
		// 按工具名分支，不按结果内容分支：current_time 的输出含秒数，
		// 用 strings.Contains(res,"5") 会让答案随运行时刻漂移（测试闪断源）。
		if lastToolName(msgs) == "calculate" {
			return &llm.AssistantTurn{Content: "答案是 5"}, nil
		}
		return &llm.AssistantTurn{Content: "当前时间已获取"}, nil
	}
	if strings.Contains(msgs[len(msgs)-1].Content, "计算") {
		return &llm.AssistantTurn{Content: "先计算", ToolCalls: []llm.ToolCall{{
			ID: "c1", Type: "function", Function: llm.ToolCallFn{Name: "calculate", Arguments: `{"expression":"2+3"}`},
		}}}, nil
	}
	return &llm.AssistantTurn{Content: "先查时间", ToolCalls: []llm.ToolCall{{
		ID: "c2", Type: "function", Function: llm.ToolCallFn{Name: "current_time", Arguments: `{}`},
	}}}, nil
}

// lastToolName 返回最近一条 assistant tool_call 的工具名，用于让假 LLM
// 按「调用了什么」而不是「返回内容像什么」作答。
func lastToolName(msgs []llm.Message) string {
	for i := len(msgs) - 1; i >= 0; i-- {
		if calls := msgs[i].ToolCalls; len(calls) > 0 {
			return calls[len(calls)-1].Function.Name
		}
	}
	return ""
}

func TestRun_AgentGroupEndToEnd(t *testing.T) {
	set := writeTaskSet(t, `[
  {"id":"a1","kind":"agent","prompt":"计算 2+3","expect_tools":["calculate"],"expect_answer":["5"],"tags":["math"]},
  {"id":"a2","kind":"agent","prompt":"现在几点","expect_tools":["current_time"],"expect_answer":["时间"]}
]`)
	out := t.TempDir()
	report, err := Run(context.Background(), RunConfig{
		SetPath:         set,
		CorpusDir:       ".",
		Group:           GroupAgent,
		Repeat:          2,
		OutDir:          out,
		TemplateVersion: "eval-template-v1",
		Chatter:         agentEvalChatter{},
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := report.PassAt1(); got != 1 {
		t.Fatalf("pass@1 = %v, want 1; results=%+v", got, report.TaskResults)
	}
	for _, tr := range report.TaskResults {
		if tr.ToolCalls != 1 {
			t.Errorf("%s tool calls = %d, want 1", tr.TaskID, tr.ToolCalls)
		}
	}
	md, err := os.ReadFile(filepath.Join(out, filepath.Base(report.MarkdownPath)))
	if err != nil {
		t.Fatalf("read report: %v", err)
	}
	if !strings.Contains(string(md), "Agent 能力评测报表") || !strings.Contains(string(md), "pass^k") {
		t.Errorf("agent report missing agent-specific title/metrics:\n%s", md)
	}
}

// TestLoadTasks_RealAgentSet 固化入仓任务集可解析（规模只作冒烟下限）。
func TestLoadTasks_RealAgentSet(t *testing.T) {
	tasks, err := LoadTasks("tasks/agent_v1.json")
	if err != nil {
		t.Fatalf("LoadTasks(agent_v1.json): %v", err)
	}
	if len(tasks) < 5 {
		t.Fatalf("agent task set too small: %d", len(tasks))
	}
	for _, task := range tasks {
		if !task.IsAgent() {
			t.Errorf("%s: kind = %q, want agent", task.ID, task.Kind)
		}
	}
}

// TestRegistryAgentHasNoSearchTool 固化 GroupAgent 的工具面：轨迹评测不依赖检索，
// search_docs 缺席是设计而非缺陷（检索组单独回答检索问题）。
func TestRegistryAgentHasNoSearchTool(t *testing.T) {
	reg, idx, err := buildRegistry(context.Background(), RunConfig{Group: GroupAgent, CorpusDir: "."})
	if err != nil {
		t.Fatalf("buildRegistry: %v", err)
	}
	if idx != nil {
		t.Error("agent group must not open retrieval index")
	}
	for _, spec := range reg.Specs() {
		if spec.Function.Name == "search_docs" {
			t.Fatal("agent group must not register search_docs")
		}
	}
}

// TestRun_AgentGroupCapturesEvidence 锁定 ④：每次运行的明细必须带原始回答与工具调用参数，
// 并进入机器可读 JSON；否则第三方只能看到计数、无法离线复核轨迹。
func TestRun_AgentGroupCapturesEvidence(t *testing.T) {
	set := writeTaskSet(t, `[{"id":"ev1","kind":"agent","prompt":"计算 2+3","expect_tools":["calculate"],"expect_answer":["5"],"max_steps":2}]`)
	out := t.TempDir()
	report, err := Run(context.Background(), RunConfig{
		SetPath:         set,
		CorpusDir:       ".",
		Group:           GroupAgent,
		Repeat:          1,
		OutDir:          out,
		TemplateVersion: "eval-template-v1",
		Chatter:         agentEvalChatter{},
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(report.TaskResults) == 0 {
		t.Fatal("no task results")
	}
	tr := report.TaskResults[0]
	if strings.TrimSpace(tr.RawAnswer) == "" {
		t.Fatalf("RawAnswer empty (④ not captured): %+v", tr)
	}
	if len(tr.ToolTrace) == 0 {
		t.Fatalf("ToolTrace empty (④ not captured): %+v", tr)
	}
	foundArgs := false
	for _, e := range tr.ToolTrace {
		if e.Name != "" && e.Args != "" {
			foundArgs = true
		}
	}
	if !foundArgs {
		t.Fatalf("ToolTrace missing name/args: %+v", tr.ToolTrace)
	}
	p, err := report.WriteJSON(out)
	if err != nil {
		t.Fatalf("WriteJSON: %v", err)
	}
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatalf("read json: %v", err)
	}
	for _, key := range []string{"RawAnswer", "ToolTrace", "Args"} {
		if !strings.Contains(string(b), key) {
			t.Fatalf("JSON report missing evidence field %q", key)
		}
	}
}

// TestToolCallEvidence_CallIDBackfill 锁定证据采集合成：成功结果按 CallID 回填，
// 失败轨迹（KindError）记为 error: <class>，避免与空成功混淆。
func TestToolCallEvidence_CallIDBackfill(t *testing.T) {
	trace := []agent.TraceStep{
		{Step: 0, Kind: agent.KindToolCall, Tool: "calculate", Detail: `{"expression":"2+3"}`, CallID: "c1"},
		{Step: 1, Kind: agent.KindToolResult, Tool: "calculate", Detail: "5", CallID: "c1"},
		{Step: 2, Kind: agent.KindToolCall, Tool: "calculate", Detail: `{"expression":"1/0"}`, CallID: "c2"},
		{Step: 3, Kind: agent.KindError, Tool: "calculate", Detail: "permanent", CallID: "c2"},
	}
	got := toolCallEvidence(trace)
	if len(got) != 2 {
		t.Fatalf("len=%d want 2: %+v", len(got), got)
	}
	if got[0].Result != "5" {
		t.Fatalf("success result = %q, want 5", got[0].Result)
	}
	if !strings.HasPrefix(got[1].Result, "error:") {
		t.Fatalf("failed tool result = %q, want error: prefix", got[1].Result)
	}
}
