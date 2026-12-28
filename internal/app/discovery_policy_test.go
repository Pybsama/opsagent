package app

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sky-bai/opsagent/pkg/notify"
	"github.com/sky-bai/opsagent/pkg/outcomes"
)

func policyFixture(t *testing.T, text string) string {
	t.Helper()
	name := filepath.Join(t.TempDir(), "policy.json")
	if err := os.WriteFile(name, []byte(text), 0600); err != nil {
		t.Fatal(err)
	}
	return name
}

func TestPolicyRejectsAmbiguity(t *testing.T) {
	for _, s := range []string{
		`{}`, `{"defaults":{"min_requests":null}}`, `{"defaults":{"min_requests":0}}`, `{"defaults":{"slow_percent":101}}`, `{"routes":[{"method":"GET","route":"/a","slow_ms":6000}]}`,
		`{"defaults":{"slow_ms":10,"slow_ms":50}}`, `{"business_result":{"field":"response.result","success_codes":[]}}`,
		`{"routes":[{"method":"POST","route":"/a/1","slow_ms":2},{"method":"POST","route":"/a/2","slow_ms":3}]}`,
		`{"defaults":{"business_percent":1}}`, `{"routes":[{"method":"GET","route":"/a?private=key","slow_ms":2}]}`,
		`{"defaults":{"min_requsts":1}}`, `{"defaults":{"slow_percent":1}}{}`, strings.Repeat("a", 65537),
	} {
		c := monitorConfig{policyFile: policyFixture(t, s), stream: streamConfig{discover: true}}
		if c.loadDiscoveryPolicy() == nil {
			t.Fatal("bad configuration accepted", s[:min(len(s), 100)])
		}
	}
}

func TestDiscoveryEvidenceTiers(t *testing.T) {
	p := discoveryRules{}.resolve("", 20, 0)
	p.BusinessEnabled = true
	for _, tc := range []struct {
		n, slow, peak, known, failures int
		status, level, reason          string
	}{
		{1, 1, 5000, 1, 0, "watch", "low", "extreme_latency"},
		{4, 2, 4000, 4, 0, "low_volume", "low", ""},
		{4, 0, 0, 4, 2, "watch", "low", "business_failure"},
		{5, 1, 1000, 5, 0, "low_volume", "medium", ""},
		{5, 2, 1000, 5, 0, "alert", "medium", "slow_fraction"},
		{10, 2, 1000, 10, 0, "alert", "medium", "slow_fraction"},
		{11, 2, 1000, 11, 0, "low_volume", "medium", ""},
		{19, 0, 0, 19, 1, "watch", "medium", "business_failure"},
		{19, 0, 0, 19, 2, "alert", "medium", "business_failure"},
		{20, 0, 0, 20, 1, "alert", "high", "business_failure"},
		{100, 1, 9999, 100, 0, "watch", "high", "extreme_latency"},
		{101, 0, 0, 1, 1, "unknown", "high", ""},
	} {
		h := discoveryHistogram{Counts: map[int]int{10: tc.n - tc.slow}, Requests: tc.n, Known: tc.known, Failures: tc.failures}
		if tc.slow != 0 {
			h.Counts[tc.peak] = tc.slow
		}
		r := classifyDiscovery(h.sample(), nil, nil, p.MinRequests, 0)
		r.addEvidence(&h, p)
		if r.Status != tc.status || r.Confidence != tc.level || r.SlowRequests != tc.slow || tc.reason != "" && !slices.Contains(r.Reasons, tc.reason) {
			t.Fatal(tc, r)
		}
	}
}

func TestPolicyVictoriaReplayAndMeasurement(t *testing.T) {
	var calls atomic.Int32
	const policy = `{"business_result":{"field":"response.code","success_codes":[0]},"defaults":{"slow_ms":500},"routes":[{"method":"POST","route":"/pay/:id","min_requests":2,"api_p95_ms":400,"extreme_ms":1500}]}`
	const end = "2025-03-02T08:25:00Z"
	const row = `{"_time":"2025-03-02T08:24:55Z","method":"POST","path":"/pay/1","duration":"700","status":"200","code":"7"}` + "\n"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		q := r.URL.Query()
		if q.Get("start") != "2025-03-02T07:55:00Z" || q.Get("end") != end || !strings.Contains(q.Get("query"), "unpack_json from _msg") || !strings.HasSuffix(q.Get("query"), "fields _time,method,path,status,duration,code") {
			t.Error("invalid projection or time")
		}
		fmt.Fprint(w, row, row)
	}))
	defer srv.Close()
	t.Setenv("OPSAGENT_VICTORIALOGS_URL", srv.URL)
	t.Setenv("OPSAGENT_VICTORIALOGS_TOKEN", "")
	args := []string{"--live", "--once", "--service", "orders", "--victorialogs", "--vl-unpack-json", "--vl-end", end, "--cri-request-message", "done", "--history", filepath.Join(t.TempDir(), "d.db"), "--window", "30m", "--discovery-policy", policyFixture(t, policy)}
	for i := 0; i < 2; i++ {
		var out strings.Builder
		if err := Run(context.Background(), append([]string{"monitor"}, args...), &out); err != nil {
			t.Fatal(err, out.String())
		}
		var e incident
		if err := json.Unmarshal([]byte(out.String()), &e); err != nil {
			t.Fatal(err)
		}
		d := e.Discovery
		if d == nil || len(d.Routes) != 1 || d.QueryStats == nil || strings.Contains(out.String(), "/pay") || e.Changed != (i == 0) {
			t.Fatal(out.String())
		}
		row1, q := d.Routes[0], d.QueryStats
		if row1.Policy == nil || !row1.Policy.Custom || row1.BusinessFailed200 != 2 || row1.SlowRequests != 2 || !slices.Equal(row1.Reasons, []string{"absolute_p95", "business_failure"}) {
			t.Fatal(row1)
		}
		if q.Queries != 1-i || q.CacheHits != i || q.Bytes != int64((1-i)*len(row)*2) || q.Rows != 2*(1-i) || q.FailedQueries != 0 || calls.Load() != 1 {
			t.Fatal(q)
		}
	}
	for _, flag := range [][]string{{"--notify", "feishu"}, {"--vl-delay", "1m"}, {"--once=false"}, {"--vl-message-field", "_msg"}} {
		if _, err := parseMonitor(context.Background(), append(args, flag...), io.Discard); err == nil {
			t.Fatal(flag)
		}
	}
}

func TestWatchAndBusinessRecovery(t *testing.T) {
	ctx := context.Background()
	j, err := openJournal(filepath.Join(t.TempDir(), "test.db"), "test", false, false)
	if err != nil {
		t.Fatal(err)
	}
	defer j.close()
	s := discoveryStore{db: j.db, width: 5 * time.Minute, end: time.Now().UTC().Truncate(5 * time.Minute)}
	s.rules.business = &outcomes.BusinessRule{Field: "code", SuccessCodes: []int{0}}
	notices := 0
	m := monitor{cfg: monitorConfig{notify: notify.Config{Channel: "feishu"}}, send: func(context.Context, notify.Config, string) error { notices++; return nil }}
	var prev incident
	run := func(n, ms int, known, failed bool, expected string, want int) {
		t.Helper()
		s.end = s.end.Add(s.width)
		for i := 0; i < n; i++ {
			if err := s.visit(outcomes.CRIRequestSample{At: s.end.Add(-time.Minute), ID: "r-1234567890123456", Method: "GET", DurationMS: ms, Status: 200, BusinessKnown: known, BusinessFailed: failed}); err != nil {
				t.Fatal(err)
			}
		}
		if err := s.save(nil, nil); err != nil {
			t.Fatal(err)
		}
		d := &discoveryReport{Start: s.end.Add(-s.width), State: "ready", MinRequests: 20}
		var old map[string]int
		if prev.Discovery != nil {
			old = prev.Discovery.Open
		}
		if err := s.build(d, 0, old); err != nil {
			t.Fatal(err)
		}
		prev, err = m.discoveryTransition(ctx, s.end, d, prev)
		if err != nil || prev.Status != expected || notices != want {
			t.Fatal(err, prev, notices)
		}
	}
	run(1, 5200, true, false, "watch", 0)
	run(5, 20, true, true, "alert", 1)
	run(3, 20, true, false, "incomplete", 1)
	run(20, 20, false, false, "incomplete", 1)
	run(20, 20, true, false, "recovered", 2)
}
