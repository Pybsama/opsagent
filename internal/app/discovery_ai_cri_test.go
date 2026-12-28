//go:build linux || darwin

package app

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestDiscoveryAICRIRestart(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", lessonFakeKey)
	dir := t.TempDir()
	ctx := context.Background()
	args := append(discoveryArgs(dir), "--api-p95-ms", "1000", "--discovery-rca", "--ai", "--ai-provider", "openai")
	cfg, err := parseMonitor(ctx, args, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	end := time.Date(2026, 4, 5, 12, 0, 0, 0, time.UTC)
	streamWrite(t, dir, strings.Repeat(streamInput(end.Add(-time.Minute), 1379, 503), 20), false)

	calls := 0
	transport := cloudTransport(func(req *http.Request) (*http.Response, error) {
		calls++
		body, err := io.ReadAll(req.Body)
		if err != nil || req.URL.String() != openAIRank.endpoint || req.Header.Get("Authorization") != "Bearer "+lessonFakeKey {
			t.Fatal("unexpected model request", err)
		}
		for _, private := range []string{lessonFakeKey, cfg.service, dir, "checkout", "request.done", "not-for-storage"} {
			if bytes.Contains(body, []byte(private)) {
				t.Fatal("private CRI data in model request")
			}
		}
		const reply = `{"primary":"http","evidence":"errors_5xx","alternative":"latency","incident_id":"","counter":""}`
		return cloudResponse(200, responsesFixture(reply)), nil
	})
	checkSelected := func(e incident) {
		t.Helper()
		if e.AIStatus != "selected" || e.Discovery == nil || len(e.Discovery.Routes) != 1 {
			t.Fatalf("expected selected review for one route, got %s (%s)", e.AIStatus, e.AIReason)
		}
		rca := e.Discovery.Routes[0].RCA
		if rca == nil || rca.RootCause != "unknown" || rca.Review == nil || rca.Review.Primary != "http" || rca.Review.NextCheck == "" {
			t.Fatalf("unexpected review: %+v", rca)
		}
		checkDiscoveryFindings(t, rca, []wantDiscoveryFinding{
			{"absolute_p95", 0, "1379 ms"},
			{"http_5xx", 0, "20/20"},
		})
	}
	run := func(first bool) {
		t.Helper()
		j, err := openJournal(cfg.history, cfg.criScope(), false, false)
		if err != nil {
			t.Fatal(err)
		}
		m := monitor{cfg: cfg, journal: j, reg: builtins, transport: transport}
		defer stopStream(&m)
		e, err := m.discoveryRound(ctx, end)
		if err != nil || e.Status != "alert" || e.Changed != first || calls != 1 {
			t.Fatalf("first=%t status=%s changed=%t calls=%d err=%v", first, e.Status, e.Changed, calls, err)
		}
		if first {
			checkSelected(e)
		}
		saved := j.snapshot().Incidents
		if len(saved) != 1 {
			t.Fatalf("expected one persisted alert, got %d", len(saved))
		}
		checkSelected(saved[0])
	}
	run(true)
	run(false)
}
