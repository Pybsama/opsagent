package app

import (
	"cmp"
	"slices"

	"github.com/sky-bai/opsagent/pkg/outcomes"
)

// Never persist a raw request as evidence. The scanner leaves BusinessKnown
// false when classification is disabled or the business result is absent.
type requestEvidence struct {
	DurationMS int    `json:"duration_ms"`
	Status     int    `json:"status"`
	Business   string `json:"business"`
}

func projectRequest(r outcomes.CRIRequestSample) requestEvidence {
	business := "unknown"
	if r.BusinessKnown {
		business = "success"
		if r.BusinessFailed {
			business = "failure"
		}
	}
	return requestEvidence{DurationMS: r.DurationMS, Status: r.Status, Business: business}
}

// Keep the first overall, first 5xx and first business failure in a single
// total order. A winner in a merged window must have won in its own batch.
// Each request is retained once even if it wins multiple categories.
func (h *discoveryHistogram) keepSample(sample requestEvidence) {
	candidates := append(h.Samples, sample)
	slices.SortFunc(candidates, func(a, b requestEvidence) int {
		if a.DurationMS != b.DurationMS {
			return cmp.Compare(b.DurationMS, a.DurationMS)
		}
		if a.Status != b.Status {
			return cmp.Compare(a.Status, b.Status)
		}
		return cmp.Compare(a.Business, b.Business)
	})
	h.Samples = candidates[:0]
	var have5xx, haveFailure bool
	for i, e := range candidates {
		is5xx, failed := e.Status >= 500, e.Business == "failure"
		if i == 0 || is5xx && !have5xx || failed && !haveFailure {
			h.Samples = append(h.Samples, e)
		}
		have5xx = have5xx || is5xx
		haveFailure = haveFailure || failed
	}
}

func (h *discoveryHistogram) validSamples() bool {
	if len(h.Samples) > 3 {
		return false
	}
	for _, e := range h.Samples {
		if h.Counts[e.DurationMS] <= 0 || e.Status < 100 || e.Status > 599 ||
			(e.Business != "unknown" && e.Business != "success" && e.Business != "failure") {
			return false
		}
	}
	return true
}
