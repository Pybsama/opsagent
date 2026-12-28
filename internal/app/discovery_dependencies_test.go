package app

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sky-bai/opsagent/pkg/victorialogs"
)

func TestRequestDependencyTimings(t *testing.T) {
	end := time.Unix(200, 0).UTC()
	interval := requestInterval{start: end.Add(-4 * time.Second), end: end.Add(time.Second)}
	num := func(n int) *int { return &n }
	for _, tc := range []struct {
		name              string
		sql, cache, queue victorialogs.Dependency
		covered           int
		states            [3]string
	}{
		{"normal", victorialogs.Dependency{Kind: "mysql", DurationMS: num(25), WaitMS: num(0)}, victorialogs.Dependency{Kind: "redis", DurationMS: num(3)}, victorialogs.Dependency{Kind: "rabbitmq", DurationMS: num(0)}, 28, [3]string{"within_limits", "within_limits", "within_limits"}},
		{"database only", victorialogs.Dependency{Kind: "mysql", DurationMS: num(1200), WaitMS: num(1000)}, victorialogs.Dependency{}, victorialogs.Dependency{}, 1200, [3]string{"elevated", "missing", "missing"}},
		{"overlapping", victorialogs.Dependency{Kind: "mysql", DurationMS: num(1800), WaitMS: num(1600)}, victorialogs.Dependency{Kind: "redis", DurationMS: num(1200)}, victorialogs.Dependency{Kind: "rabbitmq", DurationMS: num(1000)}, 2300, [3]string{"elevated", "elevated", "elevated"}},
		{"wait only", victorialogs.Dependency{Kind: "mysql", WaitMS: num(1000)}, victorialogs.Dependency{}, victorialogs.Dependency{}, -1, [3]string{"elevated", "missing", "missing"}},
		{"inconsistent", victorialogs.Dependency{Kind: "mysql", DurationMS: num(10), WaitMS: num(400)}, victorialogs.Dependency{Kind: "redis", DurationMS: num(4000)}, victorialogs.Dependency{}, -1, [3]string{"missing", "missing", "missing"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var link eventLink
			b := newDependencyBatch()
			b.observe(end, &link, interval, tc.queue)
			b.observe(end.Add(-500*time.Millisecond), &link, interval, tc.sql)
			b.observe(end.Add(-500*time.Millisecond), &link, interval, tc.sql)
			b.observe(end, &link, interval, tc.cache)
			b.finish(map[string]*eventLink{"x": &link})
			s := link.Dependencies
			if tc.covered < 0 && s.CoveredMS != nil || tc.covered >= 0 && (s.CoveredMS == nil || *s.CoveredMS != tc.covered) {
				t.Fatal(s)
			}
			for i, k := range dependencyKinds {
				if s.ByKind[k].State != tc.states[i] {
					t.Fatal(k, s.ByKind[k])
				}
			}
			if tc.name == "inconsistent" && s.Excluded != 3 {
				t.Fatal(s)
			}
		})
	}
}

func TestDependencyWindowAndRequest(t *testing.T) {
	const request = `{"_time":"2025-03-02T08:24:30Z","method":"GET","path":"/private/42","status":"502","duration":"2000","traceid":"hidden-id"}`
	const event = `{"_time":"2025-03-02T08:24:30Z","service":"orders","traceid":"hidden-id","level":"info",`
	const rows = event + `"dependency":"redis","duration_ms":1200,"memory_pct":31}` + "\n" +
		event + `"dependency":"mq","duration_ms":10}` + "\n" +
		`{"_time":"2025-03-02T08:24:30Z","service":"orders","dependency":"rabbitmq","lag":"19","previous_lag":"5"}` + "\n" +
		`{"_time":"2025-03-02T08:24:30Z","service":"orders","traceid":"other-key","dependency":"mysql","wait_ms":1800}` + "\n"
	for _, tc := range []struct{ name, body string }{
		{"mixed", rows}, {"no data", event + `"dependency":"opaque-text"}` + "\n"}, {"partial", rows + "broken"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				q := r.URL.Query().Get("query")
				if strings.Contains(q, "AND NOT") {
					if !strings.Contains(q, "dependency") || strings.Contains(q, "hidden-id") {
						t.Error("invalid projection")
					}
					io.WriteString(w, tc.body)
					return
				}
				io.WriteString(w, request)
			}))
			defer srv.Close()
			t.Setenv("OPSAGENT_VICTORIALOGS_URL", srv.URL)
			t.Setenv("OPSAGENT_VICTORIALOGS_TOKEN", "")
			history := filepath.Join(t.TempDir(), "watch.db")
			base := []string{"monitor", "--live", "--once", "--service", "orders", "--victorialogs", "--vl-end", "2025-03-02T08:25:00Z", "--history", history, "--cri-request-message", "done", "--cri-min-requests", "1", "--discovery-rca"}
			if Run(context.Background(), append(base, "--vl-dependencies"), io.Discard) == nil || calls.Load() != 0 {
				t.Fatal("accepted without a join key")
			}
			args := append(base, "--vl-trace-field", "traceid")
			var first *discoveryReport
			for i := range 2 {
				var out bytes.Buffer
				if err := Run(context.Background(), append(args, "--vl-dependencies"), &out); err != nil {
					t.Fatal(err)
				}
				var e incident
				if err := json.Unmarshal(out.Bytes(), &e); err != nil || e.Status != "alert" || e.Changed != (i == 0) || e.Discovery == nil || len(e.Discovery.Routes) != 1 {
					t.Fatal(err, out.String())
				}
				d := e.Discovery
				if i == 0 {
					first = d
				} else if !reflect.DeepEqual(d.Dependencies, first.Dependencies) || !reflect.DeepEqual(d.Routes, first.Routes) {
					t.Fatal("replay changed")
				}
				if calls.Load() != 2 || d.QueryStats.Queries != 2*(1-i) || d.Dependencies == nil {
					t.Fatal(d)
				}
				rca := d.Routes[0].RCA
				if rca == nil || rca.RootCause != "unknown" || len(rca.Application) != 1 {
					t.Fatal(out.String())
				}
				link := rca.Application[0]
				s := link.Dependencies
				window := d.Dependencies.ByKind
				switch tc.name {
				case "mixed":
					if link.State != "matched" || s == nil || s.CoveredMS == nil || *s.CoveredMS != 1200 || !slices.Equal(s.Disagreement, []string{"redis", "rabbitmq"}) {
						t.Fatal(out.String())
					}
					if s.ByKind["mysql"].State != "missing" || window["mysql"].State != "elevated" || *window["rabbitmq"].MaxLagGrowth != 14 || s.ByKind["rabbitmq"].MaxLagGrowth != nil || s.ByKind["redis"].MaxMemoryPct != nil {
						t.Fatal("window resource attributed to request")
					}
				case "no data":
					if s == nil || s.CoveredMS != nil || d.Dependencies.State != "ready" {
						t.Fatal(out.String())
					}
					for _, k := range dependencyKinds {
						if window[k].State != "missing" || s.ByKind[k].State != "missing" {
							t.Fatal(k)
						}
					}
				case "partial":
					if d.Dependencies.State != "unavailable" || len(window) != 0 || s != nil || link.State != "unavailable" {
						t.Fatal(out.String())
					}
				}
				data, err := os.ReadFile(history)
				if err != nil {
					t.Fatal(err)
				}
				for _, marker := range []string{"hidden-id", "/private", "other-key", "opaque-text", "broken"} {
					if bytes.Contains(data, []byte(marker)) || bytes.Contains(out.Bytes(), []byte(marker)) || strings.Contains(e.message(), marker) {
						t.Fatal("private data leaked")
					}
				}
				if strings.Contains(e.message(), "redis") || strings.Contains(e.message(), "rabbitmq") {
					t.Fatal("notification changed")
				}
			}
			if Run(context.Background(), args, io.Discard) == nil || calls.Load() != 2 {
				t.Fatal("accepted incompatible cache")
			}
		})
	}
}
