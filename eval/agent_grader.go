package eval

import (
	"strconv"
	"strings"

	"agent-runtime/agent"
)

// Agent 轨迹判定的首错分类（ADR-0022 决策 2）。与检索首错同一命名风格，
// 但取值集合独立：两类任务的失败原因不可互相冒充。
const (
	FirstErrorForbiddenTool = "forbidden-tool"
	FirstErrorMissingTool   = "missing-tool"
	FirstErrorForbiddenText = "forbidden-answer"
	FirstErrorWrongAnswer   = "wrong-answer"
	FirstErrorTooManySteps  = "too-many-steps"
)

// GradeTask 按任务类型分流判定。retrieval 走 ADR-0018 的引用口径，
// agent 走轨迹断言口径；调用方无需知道两套规则的区别。
func GradeTask(task Task, trace []agent.TraceStep, answer string) GradeResult {
	if task.IsAgent() {
		return gradeAgent(task, trace, answer)
	}
	return Grade(task, trace, answer)
}

// gradeAgent 按 ADR-0022 决策 2 的固定顺序做确定性判定。
// 不做任何模糊匹配或 LLM 打分：同一份 trace + answer 必须得到同一个结果，
// 否则回归门禁的「红/绿」会变成概率事件。
func gradeAgent(task Task, trace []agent.TraceStep, answer string) GradeResult {
	called := toolCallSequence(trace)

	if hit := firstPresent(task.ForbidTools, called); hit != "" {
		return GradeResult{FirstError: FirstErrorForbiddenTool}
	}
	if missing := firstMissing(task.ExpectTools, called); missing != "" {
		return GradeResult{FirstError: FirstErrorMissingTool}
	}
	if hit := firstSubstring(answer, task.ForbidAnswer); hit != "" {
		return GradeResult{FirstError: FirstErrorForbiddenText}
	}
	if missing := firstAbsentSubstring(answer, task.ExpectAnswer); missing != "" {
		return GradeResult{FirstError: FirstErrorWrongAnswer}
	}
	if task.MaxSteps > 0 && agentStepCount(trace) > task.MaxSteps {
		return GradeResult{FirstError: FirstErrorTooManySteps}
	}
	return GradeResult{Success: true}
}

// toolCallSequence 按 trace 顺序抽取被调用工具名。
// 只看 KindToolCall：工具执行失败也会先 emit tool_call（engine.go），
// 「调了但失败」仍算轨迹事实——失败原因由 error 步另行归因。
func toolCallSequence(trace []agent.TraceStep) []string {
	out := make([]string, 0, len(trace))
	for _, s := range trace {
		if s.Kind == agent.KindToolCall && s.Tool != "" {
			out = append(out, s.Tool)
		}
	}
	return out
}

// agentStepCount 返回实际发生的 LLM 步数（max Step + 1），而不是 trace 条目数：
// 一步内可能有 think + tool_call + tool_result 多条记录，按条目数会把
// max_steps 断言判得远低于真实值。
func agentStepCount(trace []agent.TraceStep) int {
	maxStep := -1
	for _, s := range trace {
		if s.Step > maxStep {
			maxStep = s.Step
		}
	}
	return maxStep + 1
}

// firstPresent 返回第一个出现在 called 里的禁止项；没有返回空串。
func firstPresent(forbidden, called []string) string {
	for _, f := range forbidden {
		for _, c := range called {
			if c == f {
				return f
			}
		}
	}
	return ""
}

// firstMissing 按「有序子序列」匹配期望工具：允许中间夹杂其它工具，
// 但不允许顺序颠倒或缺失。返回第一个未按序出现的期望工具。
func firstMissing(want, called []string) string {
	i := 0
	for _, c := range called {
		if i < len(want) && c == want[i] {
			i++
		}
	}
	if i < len(want) {
		return want[i]
	}
	return ""
}

// firstSubstring 返回 answer 中出现的第一个禁止片段。
func firstSubstring(answer string, forbidden []string) string {
	for _, f := range forbidden {
		if f != "" && strings.Contains(answer, f) {
			return f
		}
	}
	return ""
}

// firstAbsentSubstring 返回第一个未出现在 answer 中的期望片段。
func firstAbsentSubstring(answer string, expect []string) string {
	for _, e := range expect {
		if e != "" && !containsAnswer(answer, e) {
			return e
		}
	}
	return ""
}

// containsAnswer 对数值答案要求数字边界：避免 "84" 命中 "840"、"2" 命中 "12"。
// 非数值答案仍用子串匹配（保持既有语义）。
func containsAnswer(answer, want string) bool {
	if want == "" {
		return true
	}
	if _, err := strconv.ParseFloat(strings.TrimSpace(want), 64); err != nil {
		return strings.Contains(answer, want)
	}
	for i := 0; i+len(want) <= len(answer); i++ {
		if answer[i:i+len(want)] != want {
			continue
		}
		beforeOK := i == 0 || answer[i-1] < '0' || answer[i-1] > '9'
		after := i + len(want)
		afterOK := after == len(answer) || answer[after] < '0' || answer[after] > '9'
		if beforeOK && afterOK {
			return true
		}
	}
	return false
}
