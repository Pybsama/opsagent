package app

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sky-bai/opsagent/pkg/notify"
)

const mysqlChoice = `{"primary":"mysql","evidence":"mysql_slow_samples","counter":"mysql_window_disagreement","incident_id":"","alternative":"latency"}`

func aiAlert(id string) *discoveryReport {
	p := &routePolicy{routeThresholds: routeThresholds{MinRequests: 20, APIP95MS: 1000}}
	row := discoveryRow{ID: id, Status: "alert", Requests: 21, P95MS: 1800, Policy: p, Reasons: []string{"absolute_p95", "private-reason"}, Method: "private-method", Template: "private-template"}
	row.RCA = diagnoseDiscovery(row, []requestEvidence{{DurationMS: 1937, Status: 200}})
	ms := 1281
	row.RCA.Application = []eventLink{{State: "matched", Events: 1, Dependencies: &requestDependencies{
		ByKind:       map[string]*dependencyObservation{"mysql": {State: "elevated", MaxMS: &ms}, "private-key": {State: "elevated", MaxMS: &ms}},
		Disagreement: []string{"mysql", "private-key"},
	}}}
	row.RCA.Missing = []string{"private-missing"}
	row.RCA.Findings[0].Observation = "private-observation"
	return &discoveryReport{State: "ready", AlertCount: 1, Routes: []discoveryRow{row}, Open: map[string]int{id: 0}}
}

func aiMonitor(t *testing.T) *monitor {
	t.Helper()
	t.Setenv(openAIRank.keyEnv, lessonFakeKey)
	m := &monitor{cfg: monitorConfig{ai: true, aiProvider: openAIRank.command, budget: 1, service: "private-service", stream: streamConfig{discover: true, rca: true}}}
	m.transport = cloudTransport(func(*http.Request) (*http.Response, error) {
		t.Fatal("unexpected model call")
		return nil, context.Canceled
	})
	return m
}

func TestDiscoveryAIOptions(t *testing.T) {
	t.Setenv("OLLAMA_API_KEY", lessonFakeKey)
	args := victoriaArgs(t, "https://example.invalid")
	for _, flags := range []string{"--ai", "--discovery-rca --ai --once --vl-end 2025-01-01T00:00:00Z", "--discovery-rca --once --vl-backfill-days 1 --ai"} {
		if _, err := parseMonitor(context.Background(), append(args, strings.Fields(flags)...), io.Discard); err == nil {
			t.Fatal(flags)
		}
	}
	for _, flags := range []string{"--discovery-rca", "--discovery-rca --ai"} {
		c, err := parseMonitor(context.Background(), append(args, strings.Fields(flags)...), io.Discard)
		if err != nil || c.ai != strings.HasSuffix(flags, "--ai") {
			t.Fatal(flags, err)
		}
	}
}

func TestDiscoveryAIProjection(t *testing.T) {
	m := aiMonitor(t)
	d := aiAlert("private-route")
	d.Routes = append(d.Routes, aiAlert("private-second").Routes[0])
	d.AlertCount, d.Open["private-second"] = 2, 0
	notifications, calls := 0, 0
	m.cfg.notify.Channel = "feishu"
	m.send = func(_ context.Context, _ notify.Config, msg string) error {
		if strings.Contains(msg, "mysql") || strings.Contains(msg, "private-template") {
			t.Fatal("unexpected notification content")
		}
		notifications++
		return nil
	}
	m.transport = cloudTransport(func(req *http.Request) (*http.Response, error) {
		calls++
		raw, err := io.ReadAll(req.Body)
		if err != nil || notifications != 1 {
			t.Fatal("local notification must precede model request")
		}
		for _, marker := range []string{"private-", "1937", "1281", "verify", lessonFakeKey} {
			if bytes.Contains(raw, []byte(marker)) {
				t.Fatal("non-aggregate input", marker)
			}
		}
		var body struct {
			Input string
			Text  struct {
				Format struct {
					Schema struct {
						Properties map[string]struct{ Enum []string }
					}
				}
			}
		}
		var input rcaInput
		if json.Unmarshal(raw, &body) != nil || json.Unmarshal([]byte(body.Input), &input) != nil || !slices.Contains(body.Text.Format.Schema.Properties["counter"].Enum, "mysql_window_disagreement") {
			t.Fatal("counter absent from schema")
		}
		want := map[string]string{"requests": "21", "p95_ms": "1800", "mysql_slow_samples": "1", "mysql_window_disagreement": "1"}
		if !maps.Equal(input.Facts, want) || len(input.Candidates) != 2 {
			t.Fatal(input)
		}
		return cloudResponse(200, responsesFixture(mysqlChoice)), nil
	})
	e, err := m.discoveryTransition(context.Background(), time.Now(), d, incident{})
	r := d.Routes[0].RCA
	if err != nil || calls != 1 || e.AIStatus != "selected" || e.AIBudget.TotalTokens != 77 || e.NotifyStatus != "sent" || e.Status != "alert" || d.Routes[1].RCA.Review != nil {
		t.Fatal(e, err)
	}
	if r.RootCause != "unknown" || r.Review == nil || r.Review.Primary != "mysql" || r.Review.Evidence != "mysql_slow_samples" || r.Review.Counter != "mysql_window_disagreement" || r.Review.Alternative != "latency" || !strings.Contains(r.Review.NextCheck, "mysql") {
		t.Fatal(r)
	}
}

func TestDiscoveryAIFallback(t *testing.T) {
	for _, tc := range []struct{ name, answer string }{
		{"timeout", ""},
		{"unsupported", strings.Replace(mysqlChoice, `"mysql"`, `"redis"`, 1)},
		{"wrong evidence", strings.Replace(mysqlChoice, "mysql_slow_samples", "p95_ms", 1)},
		{"missing counter", strings.Replace(mysqlChoice, "mysql_window_disagreement", "", 1)},
		{"false counter", strings.Replace(mysqlChoice, "mysql_window_disagreement", "errors_5xx", 1)},
		{"same alternative", strings.Replace(mysqlChoice, "latency", "mysql", 1)},
		{"invented incident", strings.Replace(mysqlChoice, `"incident_id":""`, `"incident_id":"private-message"`, 1)},
		{"extra field", strings.TrimSuffix(mysqlChoice, "}") + `,"conclusion":"private-message"}`},
		{"duplicate key", strings.TrimSuffix(mysqlChoice, "}") + `,"primary":"mysql"}`},
		{"null", strings.Replace(mysqlChoice, `""`, "null", 1)},
		{"prose", "private-message"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := aiMonitor(t)
			calls := 0
			m.transport = cloudTransport(func(req *http.Request) (*http.Response, error) {
				calls++
				until, ok := req.Context().Deadline()
				if !ok || time.Until(until) > cloudTimeout {
					t.Fatal("missing deadline")
				}
				if tc.answer == "" {
					return nil, context.DeadlineExceeded
				}
				return cloudResponse(200, responsesFixture(tc.answer)), nil
			})
			var last incident
			for _, id := range []string{"first", "second"} {
				d := aiAlert(id)
				before, _ := json.Marshal(d)
				e, err := m.discoveryTransition(context.Background(), time.Now(), d, last)
				after, _ := json.Marshal(e.Discovery)
				if err != nil || !bytes.Equal(before, after) || e.Status != "alert" || !e.Changed || calls != 1 || e.AIBudget.Attempts != 1 || e.AIBudget.InFlight != 0 {
					t.Fatal(e, err)
				}
				status, reason := "fallback", "invalid"
				if tc.answer == "" {
					reason = "timeout"
				}
				if id == "second" {
					status, reason = "budget", "budget"
				}
				raw, _ := json.Marshal(e)
				if e.AIStatus != status || e.AIReason != reason || bytes.Contains(raw, []byte("private-message")) {
					t.Fatal(e.AIStatus, e.AIReason)
				}
				last = e
			}
		})
	}
}

func TestDiscoveryAIGates(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []string{"disabled", "low", "policy", "watch", "incomplete", "window only", "unmatched", "missing duration", "same", "recovery", "cooldown", "no samples"} {
		t.Run(tc, func(t *testing.T) {
			m := aiMonitor(t)
			d := aiAlert("r")
			r := &d.Routes[0]
			last := incident{}
			at := time.Now()
			m.cfg.ai = tc != "disabled"
			switch tc {
			case "low":
				r.Requests, r.Policy.MinRequests = 4, 1
			case "policy":
				r.Requests = 19
			case "watch":
				r.Status, d.AlertCount, d.WatchCount, d.Open = "watch", 0, 1, nil
			case "incomplete":
				d.State = "partial"
			case "window only":
				d.Dependencies = &dependencyWindow{State: "ready", ByKind: r.RCA.Application[0].Dependencies.ByKind}
				r.RCA.Application = nil
			case "unmatched":
				r.RCA.Application[0].State = "duplicate_key"
			case "missing duration":
				r.RCA.Application[0].Dependencies.ByKind["mysql"].MaxMS = nil
			case "same":
				last.Discovery = aiAlert("r")
			case "recovery":
				last.Discovery = aiAlert("r")
				last.Discovery.Open["recovered"] = 0
			case "cooldown":
				last.LastAlert = &at
				m.cfg.cooldown = time.Minute
			case "no samples":
				r.RCA.Samples = nil
			}
			e, err := m.discoveryTransition(ctx, at, d, last)
			if err != nil || r.RCA.Review != nil || e.Pending != (tc == "cooldown") {
				t.Fatal(e, err)
			}
			if m.cfg.ai && (e.AIStatus != "skipped" || e.AIBudget.Attempts != 0) || !m.cfg.ai && (e.AIStatus != "disabled" || e.AIBudget != nil) {
				t.Fatal(e)
			}
		})
	}
}

func TestDiscoveryAIVictoria(t *testing.T) {
	// A real loopback log query, with both the source and the model simulated.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Query().Get("query"), "AND NOT") {
			io.WriteString(w, `{"_time":"2025-03-02T08:24:30Z","service":"orders","traceid":"sample-19","level":"error","dependency":"redis","duration_ms":1200,"memory_pct":31}
{"_time":"2025-03-02T08:24:30Z","service":"orders","dependency":"mysql","wait_ms":1800}
`)
			return
		}
		for i := range 20 {
			fmt.Fprintf(w, `{"_time":"2025-03-02T08:24:30Z","method":"GET","path":"/private/42","status":"200","duration":%d,"traceid":"sample-%d"}`+"\n", 2000+i, i)
		}
	}))
	defer srv.Close()
	t.Setenv("OPSAGENT_VICTORIALOGS_URL", srv.URL)
	t.Setenv("OPSAGENT_VICTORIALOGS_TOKEN", "")
	t.Setenv(ollamaCloud.keyEnv, lessonFakeKey)
	ctx := context.Background()
	args := []string{"--live", "--once", "--service", "orders", "--history", t.TempDir() + "/history.db", "--victorialogs", "--cri-request-message", "done", "--api-p95-ms", "1000", "--discovery-rca", "--vl-trace-field", "traceid", "--vl-dependencies", "--ai", "--ai-provider", "ollama-cloud"}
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
		raw, err := io.ReadAll(req.Body)
		if err != nil || !bytes.Contains(raw, []byte("samples_with_errors")) || !bytes.Contains(raw, []byte(`"think":"max"`)) {
			t.Fatal("missing application evidence or thinking setting")
		}
		for _, private := range []string{"orders", "sample-", "/private", "mysql", "traceid", "2025-03", "2019", lessonFakeKey} {
			if bytes.Contains(raw, []byte(private)) {
				t.Fatal("unexpected projection", private)
			}
		}
		return cloudResponse(200, ollamaFixture(strings.ReplaceAll(mysqlChoice, "mysql", "redis"))), nil
	})
	at := time.Date(2025, 3, 2, 8, 26, 0, 0, time.UTC)
	e, err := m.discoveryRound(ctx, at)
	if err != nil || e.AIStatus != "selected" || e.Discovery.QueryStats.Queries != 2 || e.AIBudget.Attempts != 1 || e.AIThinking != "max" {
		t.Fatal(err, e)
	}
	r := e.Discovery.Routes[0].RCA
	if r.RootCause != "unknown" || r.Review == nil || r.Review.Primary != "redis" || r.Review.Counter != "redis_window_disagreement" {
		t.Fatal(r)
	}
}

func TestDiscoveryAIDeferredAlert(t *testing.T) {
	m := aiMonitor(t)
	m.cfg.cooldown = time.Minute
	m.cfg.aiProvider = deepSeek.command
	t.Setenv(deepSeek.keyEnv, lessonFakeKey)
	now := time.Now()
	ctx := context.Background()
	first, err := m.discoveryTransition(ctx, now, aiAlert("r"), incident{LastAlert: &now})
	if err != nil || !first.Pending || first.AIBudget.Attempts != 0 {
		t.Fatal(err, first)
	}
	// A different set of facts is available when the cooldown expires.
	d := aiAlert("r")
	row := &d.Routes[0]
	base := 300
	row.RCA.Application = nil
	row.Reasons = []string{"relative_p95", "business_failure"}
	row.BaselineMS = &base
	row.BusinessFailures, row.BusinessKnown = 7, 19
	row.Policy.BusinessEnabled = true
	row.RCA = diagnoseDiscovery(*row, row.RCA.Samples)
	m.transport = cloudTransport(func(req *http.Request) (*http.Response, error) {
		raw, err := io.ReadAll(req.Body)
		if err != nil || !bytes.Contains(raw, []byte("business_known")) || !bytes.Contains(raw, []byte("baseline_ms")) || bytes.Contains(raw, []byte("mysql")) {
			t.Fatal("stale or missing evidence")
		}
		const reply = `{"primary":"business","evidence":"business_failures","counter":"","incident_id":"","alternative":"latency"}`
		return cloudResponse(200, deepSeekFixture(reply)), nil
	})
	next, err := m.discoveryTransition(ctx, now.Add(time.Minute), d, first)
	if err != nil || next.Pending || next.AIStatus != "selected" || next.AIBudget.Attempts != 1 || row.RCA.Review == nil || row.RCA.Review.Primary != "business" {
		t.Fatal(err, next)
	}
}
