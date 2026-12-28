//go:build linux || darwin

package app

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"
)

func eightRouteMonitor(t *testing.T, dir string, sent *[]string) *monitor {
	t.Helper()
	m := streamMonitor(t, dir, sent)
	m.cfg.method, m.cfg.route = "", ""
	if err := m.cfg.stream.setRoutes("h=POST /h,g=POST /g,f=POST /f,e=POST /e,d=POST /d,c=POST /c,b=POST /b,a=POST /a"); err != nil {
		t.Fatal(err)
	}
	return m
}

func eightRouteStep(t *testing.T, m *monitor, end time.Time) incident {
	t.Helper()
	ctx := context.Background()
	store, view := m.readStream(ctx, end)
	e, err := m.evaluateRoutes(ctx, end, end, store.windows, view)
	if err != nil || len(e.CRIRoutes) != 8 {
		t.Fatalf("%v: status=%s routes=%d err=%v", end, e.Status, len(e.CRIRoutes), err)
	}
	return e
}

func TestCRIEightRouteTrendRetentionAcrossRestart(t *testing.T) {
	dir := t.TempDir()
	var sent []string
	m := eightRouteMonitor(t, dir, &sent)
	defer func() { stopStream(m) }()
	step := func(end time.Time, status, state string) {
		t.Helper()
		e := eightRouteStep(t, m, end)
		history := m.journal.snapshot().Incidents
		if e.Status != status || e.Changed || len(sent) != 0 || len(history) != 0 {
			t.Fatalf("%v: status=%s changed=%t notifications=%d incidents=%d", end, e.Status, e.Changed, len(sent), len(history))
		}
		for _, route := range e.CRIRoutes {
			if route.Status != status || route.Changed || route.Stream == nil || route.Stream.State != state {
				t.Fatalf("%v: unexpected route %+v", end, route)
			}
		}
	}
	var want []streamMinutePoint
	check := func() {
		t.Helper()
		got := m.journal.snapshot().CRITrend
		if len(got) != len(want) {
			t.Fatalf("got %d minutes, want %d", len(got), len(want))
		}
		for i, p := range got {
			if !p.End.Equal(want[i].End) || !slices.Equal(p.Routes, want[i].Routes) {
				t.Fatalf("minute %d: got %+v, want %+v", i, p, want[i])
			}
		}
	}

	start := time.Date(2026, 1, 10, 23, 0, 0, 0, time.UTC)
	for i := 0; i < 120; i++ {
		end := start.Add(time.Duration(i+1) * time.Minute)
		point := streamMinutePoint{End: end}
		var batch strings.Builder
		// Rotate counts 1..8 and give every minute/route a distinct latency.
		// A five-minute rolling aggregate must never replace a minute row.
		for j, label := range []string{"a", "b", "c", "d", "e", "f", "g", "h"} {
			n, ms := 1+(i+j)%8, 1+8*i+j
			line := strings.Replace(streamInput(end.Add(-time.Second), ms, 200), "/checkout", "/"+label, 1)
			batch.WriteString(strings.Repeat(line, n))
			point.Routes = append(point.Routes, streamMinuteRow{
				RouteLabel: label, State: "ready", Matched: n, P50MS: ms, P95MS: ms, P99MS: ms,
			})
		}
		want = append(want, point)
		if len(want) > 60 {
			want = want[1:]
		}
		if i == 60 {
			// The first eviction coincides with an unfinished final record.
			streamWrite(t, dir, strings.TrimSuffix(batch.String(), "\n"), true)
			step(end, "incomplete", "partial")
			partial := make([]streamMinuteRow, 8)
			for j, row := range point.Routes {
				partial[j] = streamMinuteRow{RouteLabel: row.RouteLabel, State: "partial"}
			}
			want[len(want)-1].Routes = partial
			check()
			stopStream(m)
			m = eightRouteMonitor(t, dir, &sent)
			check()
			streamWrite(t, dir, "\n", true)
			step(end, "ok", "ready")
			want[len(want)-1] = point
		} else {
			streamWrite(t, dir, batch.String(), true)
			step(end, "ok", "ready")
		}
		check()
	}
	stopStream(m)
	m = eightRouteMonitor(t, dir, &sent)
	check()
}

func TestCRIEightRoutePartialPreservesAlerts(t *testing.T) {
	dir := t.TempDir()
	var sent []string
	m := eightRouteMonitor(t, dir, &sent)
	defer stopStream(m)
	end := time.Date(2026, 1, 10, 10, 0, 0, 0, time.UTC)
	// a and b stay unhealthy. Only the unfinished h record adds a new alert.
	batch := func(at time.Time, lastStatus int) string {
		var rows strings.Builder
		for _, r := range m.cfg.stream.routes {
			ms, status := 90, 200
			switch r.label {
			case "a":
				status = 503
			case "b":
				ms = 1500
			case "h":
				status = lastStatus
			}
			line := streamInput(at.Add(-time.Second), ms, status)
			rows.WriteString(strings.Replace(line, "/checkout", r.path, 1))
		}
		return rows.String()
	}
	streamWrite(t, dir, batch(end, 200), true)
	first := eightRouteStep(t, m, end)
	if len(sent) != 2 || first.Status != "alert" {
		t.Fatal(first.Status, sent)
	}
	next := end.Add(time.Minute)
	streamWrite(t, dir, strings.TrimSuffix(batch(next, 503), "\n"), true)
	partial := eightRouteStep(t, m, next)
	history := m.journal.snapshot().Incidents
	if partial.Status != "incomplete" || partial.Changed || len(sent) != 2 || len(history) != 1 || history[0].ID != first.ID {
		t.Fatalf("partial: status=%s changed=%t notifications=%d incidents=%d", partial.Status, partial.Changed, len(sent), len(history))
	}
	for _, route := range partial.CRIRoutes {
		if route.Status != "incomplete" || route.Changed || route.Stream == nil || route.Stream.State != "partial" {
			t.Fatalf("unexpected transition during partial: %+v", route)
		}
	}
	streamWrite(t, dir, "\n", true)
	after := eightRouteStep(t, m, next)
	if !after.Changed || after.Status != "alert" || len(sent) != 3 {
		t.Fatal(after.Status, sent)
	}
	for i, route := range after.CRIRoutes {
		switch route.RouteLabel {
		case "a", "b":
			if route.Status != "alert" || route.Changed || route.Pending || route.OpenNotice != m.cfg.notify.Channel ||
				route.LastAlert == nil || !route.LastAlert.Equal(end) || !slices.Equal(route.Signals, first.CRIRoutes[i].Signals) {
				t.Fatalf("lost active alert or cooldown: %+v", route)
			}
		case "h":
			if route.Status != "alert" || !route.Changed || route.NotifyStatus != "sent" || route.Stream.Errors != 1 {
				t.Fatalf("lost new alert: %+v", route)
			}
		default:
			if route.Status != "ok" || route.Changed || route.LastAlert != nil {
				t.Fatalf("unexpected transition: %+v", route)
			}
		}
	}
}
