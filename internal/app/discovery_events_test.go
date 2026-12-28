package app

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestDiscoveryCorrelation(t *testing.T) {
	const stamp = "2025-03-02T08:24:30Z"
	const request = `{"_time":"` + stamp + `","method":"GET","path":"/private/42","status":"502","duration":"420","traceid":"hidden-id"}` + "\n"
	const event = `{"_time":"` + stamp + `","service":"orders","level":"error","traceid":"hidden-id"}` + "\n"
	const untracked = `{"_time":"` + stamp + `","method":"GET","path":"/private/42","status":"502","duration":"420"}` + "\n"
	const sensitive = "hidden-id"
	for _, tc := range []struct {
		name, req, events, state string
		queries, failed          int
	}{
		{"matched", request, event + event + strings.Replace(event, "error", "warn", 1), "matched", 2, 0},
		{"no match", request, "", "no_match", 2, 0},
		{"missing event key", request, strings.Replace(event, sensitive, "", 1), "incomplete_keys", 2, 0},
		{"wrong service", request, event + strings.Replace(event, "orders", "other", 1), "scope_mismatch", 2, 1},
		{"skew", request, strings.Replace(event, "24:30", "24:20", 1), "time_mismatch", 2, 0},
		{"unavailable", request, "broken", "unavailable", 2, 1},
		{"missing", untracked, "", "missing_key", 1, 0},
		{"reused", request + strings.Replace(request, "420", "90", 1), "", "duplicate_key", 1, 0},
		{"tie", request + strings.Replace(request, sensitive, "another-key", 1), "", "ambiguous_sample", 1, 0},
		{"projection fallback", request + "broken", "", "unavailable", 2, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				q := r.URL.Query().Get("query")
				if strings.Contains(q, sensitive) {
					t.Error("key in URL")
				}
				switch {
				case strings.Contains(q, "AND NOT"):
					fmt.Fprint(w, tc.events)
				case strings.Contains(q, "traceid"):
					fmt.Fprint(w, tc.req)
				default:
					fmt.Fprint(w, untracked)
				}
			}))
			defer srv.Close()
			t.Setenv("OPSAGENT_VICTORIALOGS_URL", srv.URL)
			t.Setenv("OPSAGENT_VICTORIALOGS_TOKEN", "")
			path := filepath.Join(t.TempDir(), "cache.db")
			args := []string{"monitor", "--live", "--once", "--service", "orders", "--victorialogs", "--vl-end", "2025-03-02T08:25:00Z", "--history", path, "--cri-request-message", "done", "--cri-min-requests", "1", "--discovery-rca"}
			var first *discoveryReport
			for i := range 2 {
				var out bytes.Buffer
				if err := Run(context.Background(), append(args, "--vl-trace-field", "traceid"), &out); err != nil {
					t.Fatal(err)
				}
				var e incident
				if err := json.Unmarshal(out.Bytes(), &e); err != nil || e.Status != "alert" || e.Changed != (i == 0) || e.Discovery == nil || len(e.Discovery.Routes) != 1 {
					t.Fatal(err, out.String())
				}
				d := e.Discovery
				a := d.Routes[0].RCA
				if a == nil || a.RootCause != "unknown" || len(a.Application) != 1 || a.Application[0].State != tc.state {
					t.Fatal(out.String())
				}
				link := a.Application[0]
				if tc.state == "matched" {
					if link.Events != 2 || link.Errors != 1 || link.Warnings != 1 || link.Duplicates != 1 || d.EventCoverage == nil || d.EventCoverage.Aligned != 1 {
						t.Fatal(link)
					}
				} else if link.Events != 0 {
					t.Fatal("unverified event attributed")
				}
				if tc.state == "time_mismatch" && (link.Outside != 1 || d.EventCoverage.Shared != 1 || d.EventCoverage.Aligned != 0) {
					t.Fatal(link)
				}
				if tc.failed > 0 && d.EventCoverage != nil {
					t.Fatal("reported partial coverage")
				}
				if calls.Load() != int32(tc.queries) || d.QueryStats.Queries != (1-i)*tc.queries || d.QueryStats.FailedQueries != (1-i)*tc.failed {
					t.Fatal(d.QueryStats)
				}
				if i == 0 {
					first = d
				} else if !reflect.DeepEqual(first.Routes, d.Routes) || !reflect.DeepEqual(first.EventCoverage, d.EventCoverage) {
					t.Fatal("unstable replay")
				}
				data, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				for _, s := range []string{sensitive, "/private", "another-key", "broken"} {
					if bytes.Contains(data, []byte(s)) || strings.Contains(e.message(), s) || strings.Contains(out.String(), s) {
						t.Fatal("leaked data")
					}
				}
				if strings.Contains(e.message(), tc.state) {
					t.Fatal("attribution in notification")
				}
			}
			if Run(context.Background(), args, io.Discard) == nil || calls.Load() != int32(tc.queries) {
				t.Fatal("shared incompatible cache")
			}
		})
	}
}

func TestDiscoveryCorrelationDeadlineAndCleanWindow(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if strings.Contains(r.URL.Query().Get("query"), "AND NOT") {
			<-r.Context().Done()
			return
		}
		fmt.Fprintf(w, `{"_time":%q,"method":"GET","path":"/ok","status":"200","duration":"10","trace_id":"test-value"}`, r.URL.Query().Get("start"))
	}))
	defer srv.Close()
	t.Setenv("OPSAGENT_VICTORIALOGS_URL", srv.URL)
	t.Setenv("OPSAGENT_VICTORIALOGS_TOKEN", "")
	args := []string{"--live", "--once", "--service", "orders", "--victorialogs", "--history", filepath.Join(t.TempDir(), "d.db"), "--cri-request-message", "done", "--vl-trace-field", "trace_id"}
	if _, err := parseMonitor(context.Background(), args, io.Discard); err == nil {
		t.Fatal("allowed without opt-in")
	}
	args = append(args, "--discovery-rca")
	if err := Run(context.Background(), append([]string{"monitor"}, args...), io.Discard); err != nil || calls.Load() != 1 {
		t.Fatal(err, calls.Load())
	}
	c, err := parseMonitor(context.Background(), args, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	end := time.Now().UTC().Truncate(time.Minute)
	d := &discoveryReport{Start: end.Add(-time.Minute), End: end, QueryStats: &queryStats{}}
	link := &eventLink{}
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	c.vl.matchEvents(ctx, d, newTraceWindow(), map[string]*eventLink{"test-value": link})
	if ctx.Err() != context.DeadlineExceeded || link.State != "unavailable" || d.QueryStats.FailedQueries != 1 {
		t.Fatal(ctx.Err(), link)
	}
}
