package app

import (
	"time"

	"github.com/sky-bai/opsagent/pkg/victorialogs"
)

// Each duration is an individual operation. Resource readings apply only to
// the service window, even if their log line also carries a matching key.
const dependencySlowMS = 1000

var dependencyKinds = [...]string{"mysql", "redis", "rabbitmq"}

type dependencyObservation struct {
	ResourceState string `json:"resource_state,omitempty"`
	State         string `json:"state"`
	MaxMS         *int   `json:"max_ms,omitempty"`
	MaxWaitMS     *int   `json:"max_wait_ms,omitempty"`
	MaxMemoryPct  *int   `json:"max_memory_pct,omitempty"`
	MaxLagGrowth  *int   `json:"max_lag_growth,omitempty"`
}

type dependencyWindow struct {
	State  string                            `json:"state"`
	ByKind map[string]*dependencyObservation `json:"by_kind,omitempty"`
}

type requestDependencies struct {
	CoveredMS    *int                              `json:"covered_ms,omitempty"`
	ByKind       map[string]*dependencyObservation `json:"by_kind"`
	Disagreement []string                          `json:"disagreement,omitempty"`
	Excluded     int                               `json:"excluded,omitempty"`
}

type requestSpans struct {
	summary  requestDependencies
	timeline dependencyTimeline
}

type dependencyBatch struct {
	window dependencyWindow
	spans  map[*eventLink]*requestSpans
}

func newObservations() map[string]*dependencyObservation {
	m := make(map[string]*dependencyObservation, len(dependencyKinds))
	for _, kind := range dependencyKinds {
		m[kind] = &dependencyObservation{State: "missing"}
	}
	return m
}

func newDependencyBatch() *dependencyBatch {
	return &dependencyBatch{window: dependencyWindow{State: "ready", ByKind: newObservations()}, spans: make(map[*eventLink]*requestSpans)}
}

func recordMax(dst **int, value *int) {
	if value != nil && (*dst == nil || **dst < *value) {
		v := *value
		*dst = &v
	}
}

// Missing, including a lone lag counter with no baseline, cannot be
// interpreted as a normal observation. Zero is a valid measurement.
func (o *dependencyObservation) add(d victorialogs.Dependency) {
	recordMax(&o.MaxMS, d.DurationMS)
	recordMax(&o.MaxWaitMS, d.WaitMS)
	recordMax(&o.MaxMemoryPct, d.MemoryPct)
	if d.PreviousLag != nil && d.Lag != nil {
		growth := *d.Lag - *d.PreviousLag
		recordMax(&o.MaxLagGrowth, &growth)
	}
	if o.MaxMemoryPct != nil || o.MaxLagGrowth != nil {
		o.ResourceState = "within_limits"
		if o.MaxMemoryPct != nil && *o.MaxMemoryPct >= 90 || o.MaxLagGrowth != nil && *o.MaxLagGrowth > 0 {
			o.ResourceState = "elevated"
		}
	}
	switch {
	case o.MaxMS != nil && *o.MaxMS >= dependencySlowMS || o.MaxWaitMS != nil && *o.MaxWaitMS >= dependencySlowMS || o.ResourceState == "elevated":
		o.State = "elevated"
	case o.MaxMS != nil || o.MaxWaitMS != nil || o.MaxMemoryPct != nil || o.MaxLagGrowth != nil:
		o.State = "within_limits"
	}
}

func (b *dependencyBatch) observe(at time.Time, link *eventLink, interval requestInterval, dep victorialogs.Dependency) {
	o := b.window.ByKind[dep.Kind]
	if o == nil {
		return
	}
	o.add(dep)
	if link == nil || interval.reused || dep.DurationMS == nil && dep.WaitMS == nil {
		return
	}
	spans := b.spans[link]
	if spans == nil {
		spans = &requestSpans{summary: requestDependencies{ByKind: newObservations()}}
		b.spans[link] = spans
	}
	// Undo the tolerance used by weak event matching. Only operations
	// fully inside the exact request lifetime can explain its duration.
	start, end := interval.start.Add(time.Second), interval.end.Add(-time.Second)
	if at.Before(start) || at.After(end) || dep.DurationMS != nil && dep.WaitMS != nil && *dep.WaitMS > *dep.DurationMS {
		spans.summary.Excluded++
		return
	}
	length := dep.DurationMS
	if length == nil {
		length = dep.WaitMS
	}
	begin := at.Add(-time.Duration(*length) * time.Millisecond)
	if begin.Before(start) {
		spans.summary.Excluded++
		return
	}
	// A wait is part of its parent operation. Without an operation time,
	// report the wait but do not guess its placement on the timeline.
	if dep.DurationMS != nil {
		spans.timeline.add(begin, at)
	}
	spans.summary.ByKind[dep.Kind].add(victorialogs.Dependency{DurationMS: dep.DurationMS, WaitMS: dep.WaitMS})
}

func (b *dependencyBatch) finish(targets map[string]*eventLink) *dependencyWindow {
	for _, link := range targets {
		spans := b.spans[link]
		if spans == nil {
			link.Dependencies = &requestDependencies{ByKind: newObservations()}
			continue
		}
		s := &spans.summary
		for _, kind := range dependencyKinds {
			req, window := s.ByKind[kind], b.window.ByKind[kind]
			if req.MaxMS != nil && s.CoveredMS == nil {
				ms := spans.timeline.coveredMS()
				s.CoveredMS = &ms
			}
			if req.State != "missing" && (window.State != req.State || window.ResourceState != "" && window.ResourceState != req.State) {
				s.Disagreement = append(s.Disagreement, kind)
			}
		}
		link.Dependencies = s
	}
	return &b.window
}
