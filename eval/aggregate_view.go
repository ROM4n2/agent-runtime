package eval

import "sort"

// 本文件承载聚合表的读取与渲染视图（从 aggregate.go 拆出，守 400 行门禁）。
// 键常量仍定义在 aggregate.go，两处同包共享，避免键名漂移。

// taskAgg 是单任务跨 repeat 的聚合视图：markdown 逐任务明细表的数据源。
type taskAgg struct {
	ID            string
	Scope         string
	Success       bool
	SuccessRate   float64
	PassPowK      bool
	SpanRecallMed float64
	StepsMed      float64
	ToolCallsMed  float64
	Tags          []string
	LatencyMSMed  float64
	FirstError    string
}

// decodeTaskAggs 从聚合表读回逐任务条目。容忍两种底层形态：内存态
// []map[string]any 与 JSON 往返后的 []any（元素为 map[string]any）——
// 报表要能被「读 JSON 再渲染」的路径复用，类型断言写死一种会静默出空表。
func decodeTaskAggs(m map[string]any) []taskAgg {
	switch raw := m[keyTasks].(type) {
	case []map[string]any:
		out := make([]taskAgg, 0, len(raw))
		for _, e := range raw {
			out = append(out, decodeTaskAgg(e))
		}
		return out
	case []any:
		out := make([]taskAgg, 0, len(raw))
		for _, e := range raw {
			em, ok := e.(map[string]any)
			if !ok {
				continue
			}
			out = append(out, decodeTaskAgg(em))
		}
		return out
	}
	return nil
}

func decodeTaskAgg(e map[string]any) taskAgg {
	return taskAgg{
		ID:            stringField(e, keyTaskID),
		Scope:         stringField(e, keyTaskScope),
		Success:       boolField(e, keyTaskSuccess),
		SuccessRate:   floatField(e, keyTaskSuccessRate),
		PassPowK:      boolField(e, keyTaskPassPowK),
		SpanRecallMed: floatField(e, keySpanRecallMedian),
		StepsMed:      floatField(e, keyTaskStepsMed),
		ToolCallsMed:  floatField(e, keyTaskToolCallsMed),
		Tags:          stringSliceField(e, keyTaskTags),
		LatencyMSMed:  floatField(e, keyTaskLatencyMSMed),
		FirstError:    stringField(e, keyTaskFirstErrorMode),
	}
}

// stringSliceField 容忍内存态 []string 与 JSON 往返后的 []any：
// 报表「读 JSON 再渲染」路径若只断言 []string，标签列会静默变空。
func stringSliceField(m map[string]any, key string) []string {
	switch raw := m[key].(type) {
	case []string:
		return raw
	case []any:
		out := make([]string, 0, len(raw))
		for _, v := range raw {
			if s, ok := v.(string); ok {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}

func stringField(m map[string]any, key string) string {
	v, _ := m[key].(string)
	return v
}

func boolField(m map[string]any, key string) bool {
	v, _ := m[key].(bool)
	return v
}

func floatField(m map[string]any, key string) float64 {
	v, _ := m[key].(float64)
	return v
}

// firstErrorCounts 取首错分布全量并按计数降序排（并列按键名升序，保证可复现）。
// 渲染在 report.go：聚合只负责把顺序排定，不负责排版。
// 容忍两种底层形态（与 decodeTaskAggs 同风格）：内存态 map[string]int 与
// JSON 往返后的 map[string]any（计数值是 float64，也可能是手工构造的 int）——
// 报表要能被「读 JSON 再渲染」的路径复用，只断言一种会让往返后的分布
// 静默渲染成「（无）」的假空报表。
func firstErrorCounts(m map[string]any) []firstErrorCount {
	var dist map[string]int
	switch raw := m[keyFirstErrorDist].(type) {
	case map[string]int:
		dist = raw
	case map[string]any:
		dist = make(map[string]int, len(raw))
		for label, v := range raw {
			switch c := v.(type) {
			case float64:
				dist[label] = int(c)
			case int:
				dist[label] = c
			}
		}
	default:
		return nil
	}
	counts := make([]firstErrorCount, 0, len(dist))
	for label, c := range dist {
		counts = append(counts, firstErrorCount{Label: label, Count: c})
	}
	sort.Slice(counts, func(i, j int) bool {
		if counts[i].Count != counts[j].Count {
			return counts[i].Count > counts[j].Count
		}
		return counts[i].Label < counts[j].Label
	})
	return counts
}

// firstErrorTop 截取首错分布前 N 项（报表「首错 Top3」用）。
func firstErrorTop(m map[string]any, n int) []firstErrorCount {
	counts := firstErrorCounts(m)
	if len(counts) > n {
		counts = counts[:n]
	}
	return counts
}

// firstErrorCount 是首错分布的一项（标签 + 计数）。
type firstErrorCount struct {
	Label string
	Count int
}
