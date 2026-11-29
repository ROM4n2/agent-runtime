package agent

import (
	"errors"
	"fmt"
)

// 治理终止错误：调用方（worker/评测）用 errors.Is 归因，禁止匹配错误字符串。
var (
	ErrBudgetExceeded = errors.New("agent budget exceeded")
	ErrToolNotAllowed = errors.New("agent tool not allowed")
)

// Limits 是单任务的运行时治理参数（ADR-0022 决策 5）。
// 零值 = 不额外限制：步数退回 MaxAgentSteps，token/工具调用/白名单均不设限。
// 放在 agent 包而不是 worker：循环内部才是唯一能保证「每一步都检查」的执行点，
// 放到外层调度器只能看到任务结束后的总量，拦不住已发生的第 N 次调用。
type Limits struct {
	MaxSteps     int      // 0 = MaxAgentSteps
	MaxToolCalls int      // 0 = 不限制
	MaxTokens    int      // 0 = 不限制；prompt + completion 累计
	AllowedTools []string // nil/空 = 全部允许
}

// maxSteps 返回本轮循环的实际步数上限。
func (l Limits) maxSteps() int {
	if l.MaxSteps > 0 {
		return l.MaxSteps
	}
	return MaxAgentSteps
}

// allowsTool 判断工具是否在白名单内；空白名单表示不启用白名单。
func (l Limits) allowsTool(name string) bool {
	if len(l.AllowedTools) == 0 {
		return true
	}
	for _, allowed := range l.AllowedTools {
		if allowed == name {
			return true
		}
	}
	return false
}

// checkTokens 在累计用量超过预算时返回可归因错误。
// 这是软边界：调用发生在检查之前，最坏超支一次调用的用量（ADR-0022 决策 5）。
func (l Limits) checkTokens(used int) error {
	if l.MaxTokens <= 0 || used <= l.MaxTokens {
		return nil
	}
	return fmt.Errorf("%w: tokens %d/%d", ErrBudgetExceeded, used, l.MaxTokens)
}

// checkToolCalls 在逻辑工具调用数超过预算时返回可归因错误。
func (l Limits) checkToolCalls(used int) error {
	if l.MaxToolCalls <= 0 || used <= l.MaxToolCalls {
		return nil
	}
	return fmt.Errorf("%w: tool calls %d/%d", ErrBudgetExceeded, used, l.MaxToolCalls)
}

// usageTokens 把一次返回的 usage 折算成计数口径：优先 prompt+completion，
// 两者皆 0 但 total 非 0 时退回 total（部分兼容端点只填 total）。
func usageTokens(prompt, completion, total int) int {
	if prompt > 0 || completion > 0 {
		return prompt + completion
	}
	return total
}
