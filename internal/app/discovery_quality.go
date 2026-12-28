package app

// A check of triage priority, not a probability or a root-cause verdict.
// Scoring uses the local contingency table, never the model's explanation.
// Keep the comparison rule and its result out of the model input.
type reviewAssessment struct {
	Status   string `json:"status"`
	Basis    string `json:"basis"`
	Expected string `json:"expected,omitempty"`
}

func assessReview(row discoveryRow, in rcaInput, primary string) reviewAssessment {
	abstain := func(reason string) reviewAssessment {
		return reviewAssessment{Status: "inconclusive", Basis: reason}
	}
	o := row.Overlap
	if o == nil {
		return abstain("no_overlap_data")
	}
	if len(in.Candidates) != 2 || in.Facts["p95_ms"] == "" || in.Facts["business_failures"] == "" {
		return abstain("other_candidates")
	}
	if o.Unknown != 0 || o.SlowUnknown != 0 {
		return abstain("unknown_outcomes")
	}
	if o.Slow < 5 {
		return abstain("few_slow_requests")
	}
	// Four in five is a conservative heuristic. Only favor the business
	// branch when failure is concentrated among slow requests compared
	// with at least five faster controls. Totals can exceed 32-bit products.
	var expected, basis string
	fast := row.Requests - o.Slow
	switch {
	case o.SlowFailed*5 <= o.Slow:
		expected, basis = "latency", "mostly_successful_slow"
	case fast >= 5 && o.SlowFailed*5 >= 4*o.Slow &&
		int64(o.SlowFailed)*int64(fast) >= 2*int64(o.Failed-o.SlowFailed)*int64(o.Slow):
		expected, basis = "business", "failures_concentrated_in_slow"
	default:
		return abstain("mixed_evidence")
	}
	status := "aligned"
	if primary != expected {
		status = "disagrees"
	}
	return reviewAssessment{Status: status, Basis: basis, Expected: expected}
}
