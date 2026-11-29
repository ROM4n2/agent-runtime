package eval

import (
	"errors"
	"fmt"
)

// ErrGateFailed 表示评测结果未达到显式阈值（ADR-0022 决策 4）。
// 它只在调用方主动开启门禁时出现；默认路径仍按 ADR-0018 以 0 退出，
// 业务结论留在报表里。
var ErrGateFailed = errors.New("eval: gate failed")

// PassAt1 返回组级 pass@1；聚合缺失时按明细现场计算（与报表同一兜底）。
func (r Report) PassAt1() float64 {
	v, _ := r.metrics()[keyPassAt1].(float64)
	return v
}

// Gate 校验 pass@1 是否达到阈值。minPassAt1 <= 0 表示不启用门禁，
// 直接放行（CLI 默认值即 0）。
func Gate(report Report, minPassAt1 float64) error {
	if minPassAt1 <= 0 {
		return nil
	}
	got := report.PassAt1()
	if got+1e-9 < minPassAt1 {
		return fmt.Errorf("%w: pass@1 %.3f < threshold %.3f", ErrGateFailed, got, minPassAt1)
	}
	return nil
}
