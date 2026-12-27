//go:build linux || darwin

package app

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestStreamMinimumCLI(t *testing.T) {
	dir := t.TempDir()
	parse := func(args []string, n string) (monitorConfig, error) {
		return parseMonitor(context.Background(), append(args, "--cri-min-requests", n), io.Discard)
	}
	for _, n := range []string{"0", "-1", "20000001", "1.5"} {
		if _, err := parse(streamArgs(dir), n); err == nil {
			t.Fatalf("accepted minimum %q", n)
		}
	}
	for _, args := range [][]string{{"--demo"}, {"--live", "--service", "svc", "--cri-file", "fixture"}} {
		if _, err := parse(args, "1"); err == nil {
			t.Fatal("accepted minimum outside follow mode")
		}
	}
	if cfg, err := parse(routeArgs(dir, threeRoutes), "20000000"); err != nil || cfg.stream.minRequests != 20000000 {
		t.Fatal("upper bound", err)
	}

	// Explicit 1 must reopen the default journal without changing the report format.
	streamWrite(t, dir, streamInput(streamMinute().Add(-time.Second), 1000, 200), false)
	first := streamRun(t, dir, false)
	again := streamRun(t, dir, false, "--cri-min-requests", "1")
	raw, err := json.Marshal(again.Stream)
	if err != nil || first.Status != "alert" || again.Status != "alert" || again.Changed || strings.Contains(string(raw), "min_requests") {
		t.Fatal("default changed", err, first, again)
	}
	args := append(streamArgs(dir), "--cri-min-requests", "2")
	if err := Run(context.Background(), append([]string{"monitor"}, args...), io.Discard); !errors.Is(err, errJournal) {
		t.Fatal("changed minimum reused history", err)
	}
}

func TestStreamMinimumRestartAndRecovery(t *testing.T) {
	dir := t.TempDir()
	var sent []string
	end := time.Date(2026, 3, 4, 5, 6, 0, 0, time.UTC)
	step := func(at time.Time, guardAI bool) incident {
		t.Helper()
		m := streamMonitor(t, dir, &sent)
		defer stopStream(m)
		m.cfg.window, m.cfg.stream.minRequests = time.Minute, 2
		if guardAI {
			m.cfg.ai = true
			provider, _ := m.cfg.rankProvider()
			t.Setenv(provider.keyEnv, "fixture")
			m.transport = cloudTransport(func(*http.Request) (*http.Response, error) {
				t.Error("insufficient sample triggered a model call")
				return nil, errors.New("offline")
			})
		}
		return streamStep(t, m, at)
	}
	streamWrite(t, dir, streamInput(end.Add(-time.Second), 1000, 200), false)
	for i := 0; i < 2; i++ {
		e := step(end, true)
		v := e.Stream
		if e.Status != "incomplete" || !slices.Contains(e.Missing, "cri") || len(e.Signals) != 0 || len(e.Samples) != 1 ||
			v.State != "ready" || v.MinRequests != 2 || v.Matched != 1 || v.Slow != 1 || v.P95MS != 1000 ||
			e.Samples[0].Metrics["p95_ms"] != 1000 || v.Triage == nil || !strings.Contains(v.Triage.Unknown, "样本") ||
			e.AIStatus != "skipped" || e.NotifyStatus != "skipped" || e.Pending || e.LastAlert != nil || len(sent) != 0 || (i > 0 && e.Changed) {
			t.Fatal(e, v, sent)
		}
	}
	// Exactly the minimum and exactly the latency threshold must alert.
	streamWrite(t, dir, streamInput(end.Add(-time.Second), 50, 200), true)
	if e := step(end, false); e.Status != "alert" || !slices.Contains(e.Signals, latencyAtLimit) || len(sent) != 1 {
		t.Fatal(e, sent)
	}
	streamWrite(t, dir, streamInput(end, 50, 200), true)
	if e := step(end.Add(time.Minute), false); e.Status != "incomplete" || e.Pending || len(sent) != 1 {
		t.Fatal("premature recovery", e, sent)
	}
	streamWrite(t, dir, streamInput(end, 50, 200), true)
	if e := step(end.Add(time.Minute), false); e.Status != "recovered" || len(sent) != 2 || !strings.Contains(sent[1], "恢复") {
		t.Fatal(e, sent)
	}
}

func TestStreamMinimumUsesWholeWindow(t *testing.T) {
	dir := t.TempDir()
	var sent []string
	m := streamMonitor(t, dir, &sent)
	defer stopStream(m)
	m.cfg.stream.minRequests = 2
	end := time.Date(2026, 3, 4, 5, 6, 0, 0, time.UTC)
	streamWrite(t, dir, streamInput(end.Add(-m.cfg.window), 1500, 200)+streamInput(end.Add(-time.Second), 50, 200), false)
	if e := streamStep(t, m, end); e.Status != "alert" || e.Stream.Matched != 2 || len(sent) != 1 {
		t.Fatal("counted only the latest minute", e, sent)
	}
}

func TestStreamMinimumIndependentRoutes(t *testing.T) {
	dir := t.TempDir()
	var sent []string
	m := routeMonitor(t, dir, &sent)
	defer stopStream(m)
	m.cfg.stream.minRequests = 2
	end := time.Date(2026, 3, 4, 5, 6, 0, 0, time.UTC)
	at := end.Add(-time.Second)
	slow := streamInput(at, 2000, 200)
	pay := strings.Replace(slow, "/checkout", "/pay", 1)
	search := strings.NewReplacer("POST", "GET", "/checkout", "/search", `"status":200`, `"status":503`).Replace(slow)
	streamWrite(t, dir, slow+pay+pay+search, false)
	e := routeStep(t, m, end)
	a, b, c := e.CRIRoutes[0], e.CRIRoutes[1], e.CRIRoutes[2]
	if a.Status != "incomplete" || a.Stream.MinRequests != 2 || a.Stream.OtherRequests != 3 ||
		b.Status != "alert" || !slices.Contains(b.Signals, latencyAtLimit) ||
		c.Status != "alert" || len(c.Signals) != 1 || !strings.Contains(c.Signals[0], "5xx") ||
		len(sent) != 2 || !strings.Contains(sent[0], "pay") || !strings.Contains(sent[1], "search") {
		t.Fatal(a, b, c, sent)
	}
	streamWrite(t, dir, slow, false)
	if gap := routeStep(t, m, end); !gap.CRIRoutes[0].hasGap() || len(sent) != 3 || !strings.Contains(sent[2], "truncated") {
		t.Fatal(gap, sent)
	}
}

func TestStreamMinimumPreservesBusinessAlert(t *testing.T) {
	dir := t.TempDir()
	var sent []string
	m := streamMonitor(t, dir, &sent)
	defer stopStream(m)
	m.cfg.criMessage, m.cfg.stream.minRequests = "", 3
	end := time.Date(2026, 3, 4, 5, 6, 0, 0, time.UTC)
	row := `2026-03-04T05:05:59Z stdout F {"service":"orders-api","method":"POST","route":"/checkout","duration_ms":2000,"status":200,"outcome":"failure"}`
	streamWrite(t, dir, strings.Replace(row, "failure", "unknown", 1)+"\n", false)
	if e := streamStep(t, m, end); !slices.Equal(e.Missing, []string{"cri"}) || len(sent) != 0 {
		t.Fatal("one source with two evidence limitations", e.Missing, sent)
	}
	streamWrite(t, dir, row+"\n", true)
	e := streamStep(t, m, end)
	if e.Status != "alert" || len(e.Signals) != 1 || !strings.Contains(e.Signals[0], "业务失败") || len(sent) != 1 {
		t.Fatal(e, sent)
	}
}

func TestStreamMinimumDoesNotHideMissingOutcome(t *testing.T) {
	dir := t.TempDir()
	var sent []string
	m := streamMonitor(t, dir, &sent)
	defer stopStream(m)
	m.cfg.criMessage, m.cfg.stream.minRequests = "", 2
	end := time.Date(2026, 3, 4, 5, 6, 0, 0, time.UTC)
	row := `2026-03-04T05:05:59Z stdout F {"service":"orders-api","method":"POST","route":"/checkout","duration_ms":50,"status":200,"outcome":"unknown"}` + "\n"
	streamWrite(t, dir, row, false)
	if e := streamStep(t, m, end); e.Status != "incomplete" || len(sent) != 0 {
		t.Fatal(e.Status, sent)
	}
	streamWrite(t, dir, row, true)
	if e := streamStep(t, m, end); e.Status != "incomplete" || !e.Changed || len(sent) != 1 {
		t.Fatal(e.Status, sent)
	}
}
