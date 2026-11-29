package eval

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
)

// 任务 scope 三分类（ADR-0018 决策 1）：in-corpus 直答、cross-chunk 跨块综合、
// out-of-corpus 考察不编造。三 scope 必须同时存在于任务集——
// 纯语料内直答题会让切分器与题目共谋，虚高命中率。
const (
	ScopeInCorpus    = "in-corpus"
	ScopeCrossChunk  = "cross-chunk"
	ScopeOutOfCorpus = "out-of-corpus"
)

// 任务类型（ADR-0022 决策 1）：空 kind 按 retrieval 处理，保证既有任务集与
// 测试语义不变；agent 任务按工具轨迹与答案片段判定，不要求检索 scope。
const (
	KindRetrieval = "retrieval"
	KindAgent     = "agent"
)

// Task 是评测集中的单条任务（ADR-0018 决策 1 的条目结构）。
// ExpectSpans 为原文 rune 偏移 [start,end)（含头不含尾），与 retrieval 的
// span 引用契约同一套坐标（ADR-0017 决策 4）。
//
// 【ADR-0018 修订注记】任务集格式由 YAML 改为 JSON 数组：仓库依赖纪律是
// 「默认零第三方依赖，引入前先立 ADR」（AGENTS.md §3），YAML 解析器不在
// 标准库；自写 YAML 子集解析器的风险（静默错解析）大于收益。
// 字段与 ADR-0018 决策 1 的 YAML 版一一对应（snake_case 标签不变），
// 文件后缀随之为 .json。判定逻辑与 span 口径不受影响。
type Task struct {
	ID          string   `json:"id"`
	Prompt      string   `json:"prompt"`
	Scope       string   `json:"scope"`
	ExpectDocs  []string `json:"expect_docs"`
	ExpectSpans [][2]int `json:"expect_spans"`

	// ---- agent 任务字段（ADR-0022 决策 1）；retrieval 任务留空 ----
	Kind         string   `json:"kind,omitempty"`
	ExpectTools  []string `json:"expect_tools,omitempty"` // 按序子序列
	ForbidTools  []string `json:"forbid_tools,omitempty"`
	ExpectAnswer []string `json:"expect_answer,omitempty"` // 全部子串命中
	ForbidAnswer []string `json:"forbid_answer,omitempty"`
	Tags         []string `json:"tags,omitempty"`
	MaxSteps     int      `json:"max_steps,omitempty"` // 0 = 不限制
}

// kind 返回任务类型；空值按 retrieval 处理（向后兼容）。
func (t Task) kind() string {
	if t.Kind == "" {
		return KindRetrieval
	}
	return t.Kind
}

// IsAgent 供 run/aggregate/report 分流，避免各处重复写 Kind 判空。
func (t Task) IsAgent() bool { return t.kind() == KindAgent }

// LoadTasks 从 JSON 文件解析任务集并做 schema 校验。
// 任务集非法 = harness 自身故障（ADR-0018 退出码语义：非 0 只表示 harness 坏，
// 不承载业务结论），因此这里一律显式报错，绝不静默跳过坏题——
// 悄悄丢掉几条题会让任务集规模与噪声带（±2/|set|）对不上。
func LoadTasks(path string) ([]Task, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("eval: read task set: %w", err)
	}
	var tasks []Task
	if err := json.Unmarshal(b, &tasks); err != nil {
		return nil, fmt.Errorf("eval: parse task set %s: %w", path, err)
	}
	if len(tasks) == 0 {
		return nil, fmt.Errorf("eval: task set %s is empty", path)
	}
	for i, t := range tasks {
		if err := t.validate(); err != nil {
			// 带上条目序号：任务集一多，光有字段名定位不到是哪条题。
			return nil, fmt.Errorf("eval: task set %s entry %d: %w", path, i, err)
		}
	}
	return tasks, nil
}

// validate 逐条校验 schema。非法项一律 error，不做任何自动修正——
// 静默修题（如把倒挂区间翻过来）会让期望值与人工核定记录脱节。
// 校验按 kind 分流：retrieval 沿用 ADR-0018 契约，agent 走轨迹断言契约（ADR-0022）。
func (t Task) validate() error {
	if t.ID == "" {
		return errors.New("id is required")
	}
	if t.Prompt == "" {
		return errors.New("prompt is required")
	}
	switch t.kind() {
	case KindRetrieval:
		return t.validateRetrieval()
	case KindAgent:
		return t.validateAgent()
	default:
		return fmt.Errorf("kind must be one of %s/%s, got %q", KindRetrieval, KindAgent, t.Kind)
	}
}

// validateRetrieval 是 ADR-0018 的既有校验，语义不变。
func (t Task) validateRetrieval() error {
	switch t.Scope {
	case ScopeInCorpus, ScopeCrossChunk, ScopeOutOfCorpus:
	default:
		return fmt.Errorf("scope must be one of %s/%s/%s, got %q",
			ScopeInCorpus, ScopeCrossChunk, ScopeOutOfCorpus, t.Scope)
	}
	// out-of-corpus 题的 expect_docs 仍须非空：那里标注的是「会被误引的文档」，
	// grader 靠它识别伪造引用；span 空表示期望无引用。
	if len(t.ExpectDocs) == 0 {
		return errors.New("expect_docs must not be empty (out-of-corpus 题也须标注文档 id，span 空表示期望无引用)")
	}
	return validateSpans(t.ExpectSpans)
}

// validateAgent 校验轨迹断言：不允许检索字段混入，且必须至少有一条可判定断言。
// 「没有断言的任务」只会贡献一个恒为成功的噪声样本，必须拒绝。
func (t Task) validateAgent() error {
	if len(t.ExpectDocs) > 0 || len(t.ExpectSpans) > 0 {
		return errors.New("agent task must not set expect_docs/expect_spans (use expect_tools/expect_answer)")
	}
	if len(t.ExpectTools) == 0 && len(t.ExpectAnswer) == 0 {
		return errors.New("agent task requires at least one of expect_tools / expect_answer")
	}
	if t.MaxSteps < 0 {
		return fmt.Errorf("max_steps must be >= 0, got %d", t.MaxSteps)
	}
	if err := overlapCheck("expect_tools", t.ExpectTools, "forbid_tools", t.ForbidTools); err != nil {
		return err
	}
	return overlapCheck("expect_answer", t.ExpectAnswer, "forbid_answer", t.ForbidAnswer)
}

// validateSpans 校验 [start,end) 区间：负起点、零长、倒挂都会让覆盖率退化。
func validateSpans(spans [][2]int) error {
	for _, s := range spans {
		if s[0] < 0 {
			return fmt.Errorf("expect_spans start must be >= 0, got %v", s)
		}
		if s[0] >= s[1] {
			return fmt.Errorf("expect_spans must be [start,end) with start < end, got %v", s)
		}
	}
	return nil
}

// overlapCheck 拒绝同一项同时出现在期望与禁止集合：两条规则互相矛盾时，
// 无论模型怎么做都必失败——这是任务集错误，不是模型错误。
func overlapCheck(wantName string, want []string, forbidName string, forbid []string) error {
	for _, w := range want {
		for _, f := range forbid {
			if w == f {
				return fmt.Errorf("%s and %s overlap on %q", wantName, forbidName, w)
			}
		}
	}
	return nil
}
