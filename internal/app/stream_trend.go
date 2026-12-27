package app

import (
	"time"

	"github.com/sky-bai/opsagent/pkg/outcomes"
)

// Reuse the committed histograms, including late arrivals still inside the
// rolling window. Never derive minute percentiles from a rolling percentile.
func (c monitorConfig) streamMinutes(end time.Time, windows []outcomes.CRIWindow, state string) []streamMinutePoint {
	count := 1
	if state == "ready" {
		count = min(trendMinutes, int(c.window/time.Minute))
	}
	points := make([]streamMinutePoint, 0, count)
	for i := count - 1; i >= 0; i-- {
		t := end.Add(-time.Duration(i) * time.Minute)
		point := streamMinutePoint{End: t, Routes: make([]streamMinuteRow, len(windows))}
		observed := false
		for j := range windows {
			label := "default"
			if len(c.stream.routes) > 0 {
				label = c.stream.routes[j].label
			}
			row := streamMinuteRow{RouteLabel: label, State: state}
			if state == "ready" {
				r, slow := windows[j].Summary(t, time.Minute, c.apiP95MS)
				switch {
				case r.Matched > 0:
					row.Matched, row.P50MS, row.P95MS, row.P99MS = r.Matched, r.P50MS, r.P95MS, r.P99MS
					row.Slow, row.Errors = slow, r.Errors5xx
					observed = true
				case windows[j].OtherRequests(t) > 0:
					row.State = "idle"
					observed = true
				default:
					row.State = "empty"
				}
			}
			point.Routes[j] = row
		}
		if observed || i == 0 {
			points = append(points, point)
		}
	}
	return points
}

// The incident can carry a sticky gap from a previous process, or reject a
// cached minute after a read error. Do not present those samples as valid.
func finalizeTrend(points []streamMinutePoint, views []*streamView) []streamMinutePoint {
	if len(points) == 0 {
		return nil
	}
	latest := points[len(points)-1]
	for i, v := range views {
		if v.HistoryGap {
			points = points[len(points)-1:]
		}
		if v.State != "ready" {
			latest.Routes[i] = streamMinuteRow{RouteLabel: latest.Routes[i].RouteLabel, State: v.State}
		}
	}
	return points
}
