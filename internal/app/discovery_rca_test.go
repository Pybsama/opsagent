package app

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestDiagnoseDiscoveryGatesAndRedaction(t *testing.T) {
	const raw = "private-input"
	samples := []requestEvidence{{5000, 200, raw}, {400, 500, "unknown"}, {300, 200, "failure"}, {100, 200, "success"}}
	row := discoveryRow{ID: raw, Method: raw, Template: raw, Reasons: []string{raw, "extreme_latency"}, Requests: 4, MaxMS: 5000}
	for _, status := range []string{"ok", "learning", "low_volume", "unknown", raw} {
		row.Status = status
		if diagnoseDiscovery(row, samples) != nil {
			t.Fatalf("unexpected diagnosis for %s", status)
		}
	}
	row.Status = "watch"
	if diagnoseDiscovery(row, nil) != nil {
		t.Fatal("diagnosed a window without samples")
	}
	p := discoveryRules{}.resolve("", 20, 0)
	row.Policy = &p
	rca := diagnoseDiscovery(row, samples)
	if rca == nil || rca.RootCause != "unknown" || len(rca.Missing) == 0 || len(rca.Samples) != 3 ||
		rca.Samples[0].Business != "unknown" || samples[0].Business != raw {
		t.Fatalf("unexpected diagnosis or modified input: %+v", rca)
	}
	data, err := json.Marshal(rca)
	if err != nil || strings.Contains(string(data), raw) || !strings.Contains(string(data), `"sample_index":0`) {
		t.Fatal(string(data), err)
	}
}

func TestDiagnoseDiscoveryReferences(t *testing.T) {
	p := discoveryRules{}.resolve("", 20, 600)
	p.BusinessEnabled = true
	h := discoveryHistogram{Counts: map[int]int{7000: 1, 720: 17, 410: 1, 310: 1}, Requests: 20, Errors: 1, Known: 15, Failures: 1, Failed200: 1}
	base := 150
	row := classifyAgainst(h.sample(), p.MinRequests, p.APIP95MS, &base, "frozen", 0)
	row.addEvidence(&h, p)
	rca := diagnoseDiscovery(row, []requestEvidence{{7000, 200, "success"}, {410, 502, "unknown"}, {310, 200, "failure"}})
	checkDiscoveryFindings(t, rca, []wantDiscoveryFinding{
		{"relative_p95", 0, "720 ms，基线为 150 ms"},
		{"absolute_p95", 0, "720 ms，达到 600 ms"},
		{"extreme_latency", 0, "7000 ms"},
		{"http_5xx", 1, "1/20"},
		{"business_failure", 2, "1/20 次，业务结果已知 15 次"},
		{"business_failed_200", 2, "1 次返回 HTTP 200"},
	})
}

func TestDiagnoseDiscoverySparseOverlap(t *testing.T) {
	p := discoveryRules{}.resolve("", 20, 0)
	p.BusinessEnabled = true
	p.SlowMS = 900
	h := discoveryHistogram{Counts: map[int]int{950: 1, 900: 1, 80: 3}, Requests: 5, Errors: 1, Known: 2, Failures: 2, Failed200: 1}
	row := classifyDiscovery(h.sample(), nil, nil, p.MinRequests, p.APIP95MS)
	row.addEvidence(&h, p)
	// A single slow 503 wins all three sample categories. The HTTP 200
	// business failure is known only from the aggregate.
	rca := diagnoseDiscovery(row, []requestEvidence{{950, 503, "failure"}})
	checkDiscoveryFindings(t, rca, []wantDiscoveryFinding{
		{"low_volume", -1, "5 次请求"},
		{"slow_fraction", 0, "900 ms 的请求有 2/5"},
		{"http_5xx", 0, "1/5"},
		{"business_failure", 0, "2/5"},
		{"business_failed_200", -1, "1 次返回 HTTP 200"},
	})
}

type wantDiscoveryFinding struct {
	signal string
	index  int
	fact   string
}

func checkDiscoveryFindings(t *testing.T, rca *discoveryRCA, want []wantDiscoveryFinding) {
	t.Helper()
	if rca == nil || len(rca.Findings) != len(want) {
		t.Fatalf("unexpected diagnosis: %+v", rca)
	}
	for i, w := range want {
		got := rca.Findings[i]
		index := -1
		if got.SampleIndex != nil {
			index = *got.SampleIndex
		}
		if got.Signal != w.signal || index != w.index || !strings.Contains(got.Observation, w.fact) || got.NextCheck == "" {
			t.Errorf("finding %+v (sample %d), want %+v", got, index, w)
		}
	}
}
