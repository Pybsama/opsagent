package app

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"
)

func qualityAlert(o discoveryOverlap) *discoveryReport {
	d := aiAlert("private-route")
	r := &d.Routes[0]
	r.Requests = 40
	r.Reasons = []string{"absolute_p95", "business_failure"}
	r.Policy.BusinessEnabled = true
	r.BusinessFailures, r.BusinessKnown = o.Failed, r.Requests-o.Unknown
	r.Overlap = &o
	r.RCA = diagnoseDiscovery(*r, r.RCA.Samples)
	return d
}

func TestDiscoveryQualityAssessment(t *testing.T) {
	for _, tc := range []struct {
		name                        string
		slow, both, failed, unknown int
		primary, status, expected   string
	}{
		{"disjoint", 10, 0, 20, 0, "business", "disagrees", "latency"},
		{"boundary", 10, 2, 3, 0, "latency", "aligned", "latency"},
		{"near boundary", 10, 3, 4, 0, "business", "inconclusive", ""},
		{"concentrated", 10, 8, 20, 0, "business", "aligned", "business"},
		{"wrong priority", 10, 9, 11, 0, "latency", "disagrees", "business"},
		{"widespread", 10, 8, 21, 0, "business", "inconclusive", ""},
		{"few controls", 36, 35, 35, 0, "business", "inconclusive", ""},
		{"few slow", 4, 0, 3, 0, "latency", "inconclusive", ""},
		{"unknown outcomes", 10, 0, 1, 1, "latency", "inconclusive", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := qualityAlert(discoveryOverlap{ThresholdMS: 1000, Slow: tc.slow, SlowFailed: tc.both, Failed: tc.failed, Unknown: tc.unknown}).Routes[0]
			a := assessReview(r, discoveryEvidence(r), tc.primary)
			if a.Status != tc.status || a.Expected != tc.expected || a.Basis == "" {
				t.Fatal(a)
			}
		})
	}
	r := qualityAlert(discoveryOverlap{ThresholdMS: 1000, Slow: 10, Failed: 1}).Routes[0]
	r.Errors5xx = 1
	r.Reasons = append(r.Reasons, "http_5xx")
	if a := assessReview(r, discoveryEvidence(r), "http"); a.Basis != "other_candidates" {
		t.Fatal(a)
	}
	r.Overlap = nil
	if a := assessReview(r, discoveryEvidence(r), "http"); a.Basis != "no_overlap_data" {
		t.Fatal(a)
	}
}

func TestDiscoveryQualityReview(t *testing.T) {
	m := aiMonitor(t)
	d := qualityAlert(discoveryOverlap{ThresholdMS: 1000, Slow: 10, Failed: 9})
	m.transport = cloudTransport(func(req *http.Request) (*http.Response, error) {
		raw, err := io.ReadAll(req.Body)
		var body struct{ Input string }
		var in rcaInput
		if err != nil || json.Unmarshal(raw, &body) != nil || json.Unmarshal([]byte(body.Input), &in) != nil {
			t.Fatal("unreadable request")
		}
		for key, want := range map[string]string{"slow_requests": "10", "slow_failed": "0", "slow_unknown": "0", "slow_threshold_ms": "1000", "business_failures": "9"} {
			if in.Facts[key] != want {
				t.Fatal(key)
			}
		}
		for _, private := range []string{"private-", "assessment", "mostly_successful_slow", "expected", "disagrees"} {
			if bytes.Contains(raw, []byte(private)) {
				t.Fatal("model received private context or score")
			}
		}
		const reply = `{"primary":"business","evidence":"business_failures","counter":"","incident_id":"","alternative":"latency"}`
		return cloudResponse(200, responsesFixture(reply)), nil
	})
	e, err := m.discoveryTransition(context.Background(), time.Now(), d, incident{})
	r := d.Routes[0].RCA
	if err != nil || e.AIStatus != "selected" || e.Status != "alert" || r.RootCause != "unknown" || r.Review == nil || r.Review.Primary != "business" || r.Review.Assessment.Status != "disagrees" || e.AIBudget.Attempts != 1 {
		t.Fatal(err, r, e.AIStatus)
	}
}

// Validate the CLI threshold, transport, local scoring and history together.
// The first 12 requests are slow successes; the only failures are faster.
func TestDiscoveryQualityVictoriaRound(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for i := range 24 {
			ms, code := 1600, 0
			if i >= 12 {
				ms, code = 1100, 1
			}
			fmt.Fprintf(w, `{"_time":"2025-03-02T08:24:30Z","method":"GET","path":"/private","status":200,"duration":%d,"code":%d}`+"\n", ms, code)
		}
	}))
	defer srv.Close()
	t.Setenv("OPSAGENT_VICTORIALOGS_URL", srv.URL)
	t.Setenv("OPSAGENT_VICTORIALOGS_TOKEN", "")
	t.Setenv(ollamaCloud.keyEnv, lessonFakeKey)
	policy := policyFixture(t, `{"business_result":{"field":"response.code","success_codes":[0]}}`)
	args := []string{"--live", "--once", "--service", "orders", "--history", filepath.Join(t.TempDir(), "test.db"), "--victorialogs", "--cri-request-message", "done", "--vl-unpack-json", "--api-p95-ms", "1500", "--discovery-rca", "--discovery-policy", policy, "--ai", "--ai-provider", "ollama-cloud", "--ai-thinking", "max", "--ai-budget", "1"}
	ctx := context.Background()
	c, err := parseMonitor(ctx, args, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	j, err := openJournal(c.history, c.victoriaScope(), false, false)
	if err != nil {
		t.Fatal(err)
	}
	defer j.close()
	m := monitor{cfg: c, journal: j}
	m.transport = cloudTransport(func(req *http.Request) (*http.Response, error) {
		var body struct {
			Messages []chatMessage
			Think    string
		}
		var in rcaInput
		if json.NewDecoder(req.Body).Decode(&body) != nil || len(body.Messages) != 2 || body.Think != "max" || json.Unmarshal([]byte(body.Messages[1].Content), &in) != nil || in.Facts["slow_failed"] != "0" || in.Facts["slow_requests"] != "12" || in.Facts["slow_threshold_ms"] != "1500" {
			t.Fatal("unexpected model projection")
		}
		const answer = `{"primary":"latency","alternative":"business","evidence":"p95_ms","counter":"","incident_id":""}`
		return cloudResponse(200, ollamaFixture(answer)), nil
	})
	e, err := m.discoveryRound(ctx, time.Date(2025, 3, 2, 8, 26, 0, 0, time.UTC))
	if err != nil || e.AIStatus != "selected" || len(e.Discovery.Routes) != 1 {
		t.Fatal(err, e.AIStatus)
	}
	row := j.snapshot().Incidents[0].Discovery.Routes[0]
	if row.SlowRequests != 24 || row.Overlap == nil || row.Overlap.Slow != 12 || row.Overlap.SlowFailed != 0 || row.RCA.Review.Assessment.Status != "aligned" || row.RCA.RootCause != "unknown" {
		t.Fatal(row)
	}
}
