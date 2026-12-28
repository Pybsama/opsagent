package app

import "github.com/sky-bai/opsagent/pkg/outcomes"

type discoveryOverlap struct {
	ThresholdMS int `json:"threshold_ms"`
	Slow        int `json:"slow"`
	SlowFailed  int `json:"slow_failed"`
	SlowUnknown int `json:"slow_unknown"`
	Failed      int `json:"failed"`
	Unknown     int `json:"unknown"`
}

// The inclusive absolute P95 limit takes precedence for this comparison
// only. The existing slow_fraction alert always uses SlowMS.
func (p routePolicy) overlapThreshold() int {
	if p.APIP95MS > 0 {
		return p.APIP95MS
	}
	return p.SlowMS
}

// Persist only the two joint counts missing from the duration histogram
// and business totals. A nil pointer marks unavailable joint evidence.
type slowBusinessCounts struct {
	ThresholdMS, SlowFailed, SlowUnknown int
}

func (c *slowBusinessCounts) record(r outcomes.CRIRequestSample) {
	if c == nil || r.DurationMS < c.ThresholdMS {
		return
	}
	if !r.BusinessKnown {
		c.SlowUnknown++
	} else if r.BusinessFailed {
		c.SlowFailed++
	}
}

// Called after merging request totals. Legacy or differently thresholded
// batches cannot be combined into a complete joint count.
func (h *discoveryHistogram) mergeBusiness(delta *discoveryHistogram) {
	if h.Requests == delta.Requests {
		h.Joint = delta.Joint
		return
	}
	if h.Joint == nil || delta.Joint == nil || h.Joint.ThresholdMS != delta.Joint.ThresholdMS {
		h.Joint = nil
		return
	}
	h.Joint.SlowFailed += delta.Joint.SlowFailed
	h.Joint.SlowUnknown += delta.Joint.SlowUnknown
}

func (h *discoveryHistogram) overlap(p routePolicy) *discoveryOverlap {
	c := h.Joint
	if c == nil || !p.BusinessEnabled || c.ThresholdMS != p.overlapThreshold() {
		return nil
	}
	return &discoveryOverlap{
		ThresholdMS: c.ThresholdMS, SlowFailed: c.SlowFailed, SlowUnknown: c.SlowUnknown,
		Failed: h.Failures, Unknown: h.Requests - h.Known,
	}
}
