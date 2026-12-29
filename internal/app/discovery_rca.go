package app

import (
	"fmt"
	"slices"
)

type discoveryRCA struct {
	Recall      *caseRecall        `json:"case_recall,omitempty"`
	Review      *discoveryReview   `json:"review,omitempty"`
	Application []eventLink        `json:"application_events,omitempty"`
	RootCause   string             `json:"root_cause"`
	Missing     []string           `json:"missing"`
	Samples     []requestEvidence  `json:"samples"`
	Findings    []discoveryFinding `json:"findings"`
}

type discoveryFinding struct {
	Signal      string `json:"signal"`
	Observation string `json:"observation"`
	SampleIndex *int   `json:"sample_index,omitempty"` // zero-based, absent for aggregate evidence alone
	NextCheck   string `json:"next_check"`
}

// diagnoseDiscovery explains a classified window without changing its reasons.
// A sample illustrates an observation. Only the window counts establish rates
// and percentiles, and different observations may refer to the same request.
func diagnoseDiscovery(row discoveryRow, samples []requestEvidence) *discoveryRCA {
	if (row.Status != "alert" && row.Status != "watch") || len(samples) == 0 {
		return nil
	}
	rca := &discoveryRCA{
		RootCause: "unknown",
		Missing:   []string{"缺少同一请求的调用链、分段耗时和关联错误日志，根因未知。"},
		Samples:   slices.Clone(samples[:min(3, len(samples))]),
	}
	for i, s := range rca.Samples {
		if s.Business != "success" && s.Business != "failure" {
			rca.Samples[i].Business = "unknown"
		}
	}
	add := func(signal, observation, next string, matches func(requestEvidence) bool) {
		f := discoveryFinding{Signal: signal, Observation: observation, NextCheck: next}
		if matches != nil {
			if i := slices.IndexFunc(rca.Samples, matches); i >= 0 {
				f.SampleIndex = &i
			}
		}
		rca.Findings = append(rca.Findings, f)
	}

	p := row.Policy
	tail := func(s requestEvidence) bool { return s.DurationMS >= row.P95MS }
	if slices.Contains(row.Reasons, "relative_p95") && row.BaselineMS != nil {
		add("relative_p95", fmt.Sprintf("P95 为 %d ms，基线为 %d ms。", row.P95MS, *row.BaselineMS),
			"对比当前窗和基线窗口的请求量与耗时分布。", tail)
	}
	if slices.Contains(row.Reasons, "absolute_p95") && p != nil {
		add("absolute_p95", fmt.Sprintf("P95 为 %d ms，达到 %d ms 阈值。", row.P95MS, p.APIP95MS),
			"查看耗时达到阈值的请求，逐段核对调用耗时。", tail)
	}
	if slices.Contains(row.Reasons, "extreme_latency") && p != nil {
		add("extreme_latency", fmt.Sprintf("最大耗时 %d ms，极慢阈值 %d ms。", row.MaxMS, p.ExtremeMS),
			"核对最长请求的调用链和重试记录。", func(s requestEvidence) bool { return s.DurationMS == row.MaxMS })
	}
	if p != nil && row.Requests < p.MinRequests {
		add("low_volume", fmt.Sprintf("本窗仅 %d 次请求，常规判断至少需 %d 次。", row.Requests, p.MinRequests),
			"查看相邻完整窗口，核对异常是否重复出现。", nil)
	}
	if slices.Contains(row.Reasons, "slow_fraction") && p != nil {
		add("slow_fraction", fmt.Sprintf("耗时至少 %d ms 的请求有 %d/%d 次，比例阈值 %d%%。", p.SlowMS, row.SlowRequests, row.Requests, p.SlowPercent),
			"对比多次慢请求的分段耗时，检查是否集中在同一环节。", func(s requestEvidence) bool { return s.DurationMS >= p.SlowMS })
	}
	if row.Errors5xx > 0 {
		add("http_5xx", fmt.Sprintf("HTTP 5xx 有 %d/%d 次。", row.Errors5xx, row.Requests),
			"按状态码查看网关和应用错误日志，核对响应来源。", func(s requestEvidence) bool { return s.Status >= 500 && s.Status < 600 })
	}
	if row.BusinessFailures > 0 {
		add("business_failure", fmt.Sprintf("已确认业务失败 %d/%d 次，业务结果已知 %d 次。", row.BusinessFailures, row.Requests, row.BusinessKnown),
			"核对业务码字段和成功码规则，再查看失败分类。", func(s requestEvidence) bool { return s.Business == "failure" })
	}
	if row.BusinessFailed200 > 0 {
		add("business_failed_200", fmt.Sprintf("业务失败中有 %d 次返回 HTTP 200。", row.BusinessFailed200),
			"查看 HTTP 200 请求的业务错误记录，核对失败分支。", func(s requestEvidence) bool { return s.Status == 200 && s.Business == "failure" })
	}
	return rca
}
