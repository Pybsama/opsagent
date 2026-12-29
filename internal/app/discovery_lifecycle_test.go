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
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sky-bai/opsagent/pkg/notify"
)

// Exercise the persisted alert through cache replay, a source outage, a
// low-volume window and a real recovery. Both external sinks are test doubles.
func TestDiscoveryReviewLifecycle(t *testing.T) {
	end := time.Date(2026, 1, 2, 12, 0, 0, 0, time.UTC)
	var queries atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		queries.Add(1)
		to, err := time.Parse(time.RFC3339, r.URL.Query().Get("end"))
		if err != nil {
			t.Error(err)
			return
		}
		n, ms, status := 20, 1800, 503
		switch to.Sub(end) {
		case 0:
		case 5 * time.Minute:
			http.Error(w, "fixture-private", http.StatusServiceUnavailable)
			return
		case 10 * time.Minute:
			n, ms, status = 1, 100, 200
		case 15 * time.Minute:
			ms, status = 100, 200
		default:
			t.Error("unexpected query window", to)
			return
		}
		for range n {
			fmt.Fprintf(w, `{"_time":%q,"method":"GET","path":"/fixture-private/42","duration":%d,"status":%d}`+"\n", to.Add(-time.Minute).Format(time.RFC3339), ms, status)
		}
	}))
	defer srv.Close()
	t.Setenv(openAIRank.keyEnv, lessonFakeKey)
	ctx := context.Background()
	cfg, err := parseMonitor(ctx, append(victoriaArgs(t, srv.URL), "--once", "--discovery-rca", "--api-p95-ms", "1000", "--ai", "--ai-provider", "openai", "--ai-budget", "2"), io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	cfg.notify.Channel = "feishu"
	var attempts, notices int
	run := func(minutes int, want string, reads int32, sent int) incident {
		t.Helper()
		j, err := openJournal(cfg.history, cfg.victoriaScope(), false, false)
		if err != nil {
			t.Fatal(err)
		}
		defer j.close()
		m := monitor{cfg: cfg, journal: j}
		m.send = func(_ context.Context, _ notify.Config, msg string) error {
			notices++
			if strings.Contains(msg, "fixture-private") || notices == 1 && attempts != 0 || notices == 2 && !strings.Contains(msg, "已恢复") {
				t.Fatal("invalid notice or ordering")
			}
			return nil
		}
		m.transport = cloudTransport(func(req *http.Request) (*http.Response, error) {
			attempts++
			raw, err := io.ReadAll(req.Body)
			if err != nil || bytes.Contains(raw, []byte("fixture-private")) || attempts > 2 {
				t.Fatal("invalid retry or projection")
			}
			// Neither attempt may introduce an unsupported database hypothesis.
			return cloudResponse(200, responsesFixture(`{"primary":"mysql","alternative":"http","evidence":"fixture-private","counter":"","incident_id":""}`)), nil
		})
		e, err := m.discoveryRound(ctx, end.Add(time.Duration(minutes+1)*time.Minute))
		if err != nil || e.Status != want || queries.Load() != reads || notices != sent || attempts != 2 || e.AIBudget == nil {
			t.Fatalf("minute %d: err=%v state=%s queries=%d notices=%d attempts=%d", minutes, err, e.Status, queries.Load(), notices, attempts)
		}
		if want != "recovered" && len(e.Discovery.Open) != 1 {
			t.Fatal("lost open incident")
		}
		if want == "recovered" && len(e.Discovery.Open) != 0 {
			t.Fatal("did not close incident")
		}
		data, err := json.Marshal(j.snapshot())
		if err != nil || bytes.Contains(data, []byte("fixture-private")) {
			t.Fatal("unsafe history")
		}
		return e
	}
	first := run(0, "alert", 1, 1)
	r := first.Discovery.Routes[0].RCA
	if first.AIStatus != "fallback" || first.AIRepair == nil || first.AIRepair.Status != "failed" || first.AIBudget.Attempts != 2 || first.AIBudget.Remaining != 0 || r == nil || r.Review != nil || r.RootCause != "unknown" || len(r.Findings) < 2 {
		t.Fatal("invalid proposal displaced local evidence")
	}
	replay := run(0, "alert", 1, 1)
	if replay.Changed || replay.Discovery.QueryStats.CacheHits != 1 || replay.AIBudget.Attempts != 0 {
		t.Fatal("replay repeated work")
	}
	run(5, "incomplete", 2, 1)
	run(10, "incomplete", 3, 1)
	run(15, "recovered", 4, 2)
	raw, err := os.ReadFile(cfg.history)
	if err != nil || bytes.Contains(raw, []byte("fixture-private")) {
		t.Fatal("unsafe persisted bytes")
	}
}
