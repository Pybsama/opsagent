package app

import (
	"encoding/json"
	"math"
	"slices"
	"testing"
)

func TestDiscoveryBaselineSelection(t *testing.T) {
	same := []discoverySample{{20, 110, 0}, {19, 5000, 0}, {20, 100, 0}, {30, 1500, 0}}
	recent := []discoverySample{{20, 200, 0}, {20, 100, 0}, {20, 300, 0}, {20, 101, 0}}
	before := slices.Clone(same)
	current := discoverySample{100, 180, 0}
	r := classifyDiscovery(current, same, recent, 20, 0)
	if r.BaselineSource != "same_time" || r.BaselineWindows != 3 || r.BaselineMS == nil || *r.BaselineMS != 110 ||
		r.Ratio == nil || *r.Ratio != 1.64 || r.Status != "ok" || !slices.Equal(same, before) {
		t.Fatal(r)
	}
	r = classifyDiscovery(current, same[:3], recent, 20, 0)
	if r.BaselineSource != "recent" || r.BaselineWindows != 4 || r.BaselineMS == nil || *r.BaselineMS != 150 {
		t.Fatal(r)
	}
	r = classifyDiscovery(current, same[:3], recent[:2], 20, 0)
	if r.Status != "learning" || r.BaselineSource != "learning" || r.BaselineMS != nil || r.Ratio != nil || len(r.Reasons) != 0 {
		t.Fatal(r)
	}
}

func TestDiscoveryAlertBoundaries(t *testing.T) {
	for _, tc := range []struct {
		name           string
		current        discoverySample
		base, absolute int
		status         string
		reasons        []string
	}{
		{"low volume", discoverySample{19, 1000, 19}, 100, 500, "low_volume", nil},
		{"no samples", discoverySample{}, -1, 0, "low_volume", nil},
		{"all equal thresholds", discoverySample{100, 200, 1}, 100, 200, "alert", []string{"relative_p95", "absolute_p95", "http_5xx"}},
		{"minimum inclusive", discoverySample{20, 150, 0}, 50, 0, "alert", []string{"relative_p95"}},
		{"delta below 100", discoverySample{20, 149, 0}, 50, 0, "ok", nil},
		{"rounded ratio is not a trigger", discoverySample{101, 599, 1}, 300, 600, "ok", nil},
		{"learning with errors", discoverySample{101, 1, 2}, -1, 0, "alert", []string{"http_5xx"}},
		{"learning with latency", discoverySample{100, 200, 0}, -1, 200, "alert", []string{"absolute_p95"}},
		{"zero median", discoverySample{100, 200, 0}, 0, 200, "alert", []string{"absolute_p95"}},
		{"large median", discoverySample{math.MaxInt, math.MaxInt, math.MaxInt / 100}, math.MaxInt - 1, 0, "ok", nil},
		{"large errors", discoverySample{math.MaxInt, 100, math.MaxInt/100 + 1}, 100, 0, "alert", []string{"http_5xx"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var samples []discoverySample
			if tc.base >= 0 {
				for i := 0; i < 4; i++ {
					samples = append(samples, discoverySample{20, tc.base, 0})
				}
			}
			r := classifyDiscovery(tc.current, nil, samples, 20, tc.absolute)
			if r.Status != tc.status || !slices.Equal(r.Reasons, tc.reasons) {
				t.Fatal(r)
			}
			if tc.base == 0 && (r.BaselineMS == nil || *r.BaselineMS != 0 || r.Ratio != nil) {
				t.Fatal(r)
			}
		})
	}
}

func TestDiscoveryRowJSON(t *testing.T) {
	r := classifyDiscovery(discoverySample{100, 0, 0}, nil, nil, 1, 0)
	r.ID, r.Method = "a", "GET"
	b, err := json.Marshal(r)
	if err != nil || string(b) != `{"max_ms":0,"slow_requests":0,"business_known":0,"business_failures":0,"business_failed_200":0,"id":"a","method":"GET","requests":100,"p95_ms":0,"errors_5xx":0,"baseline_source":"learning","baseline_windows":0,"status":"learning","reasons":[]}` {
		t.Fatal(string(b), err)
	}
}
