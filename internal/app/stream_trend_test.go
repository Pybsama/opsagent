//go:build linux || darwin

package app

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestCRIMinuteTrendNoTransitionsAndRestart(t *testing.T) {
	end := time.Date(2026, 1, 10, 10, 0, 0, 0, time.UTC)
	dir := t.TempDir()
	var sent []string
	m := streamMonitor(t, dir, &sent)
	for i := 0; i < 65; i++ {
		now := end.Add(time.Duration(i) * time.Minute)
		streamWrite(t, dir, streamInput(now.Add(-time.Second), 1100+10*i, 200), true)
		if e := streamStep(t, m, now); e.Changed != (i == 0) || e.Status != "alert" {
			t.Fatal(i, e)
		}
	}
	stopStream(m)
	if len(sent) != 1 {
		t.Fatal(sent)
	}
	db, err := openJournal(filepath.Join(dir, "history.db"), "", false, true)
	if err != nil {
		t.Fatal(err)
	}
	defer db.close()
	r := httptest.NewRequest(http.MethodGet, "http://localhost/api/incidents", nil)
	out := httptest.NewRecorder()
	db.handler("localhost").ServeHTTP(out, r)
	var v incidentView
	if out.Code != 200 || json.Unmarshal(out.Body.Bytes(), &v) != nil || len(v.CRITrend) != 60 || len(v.Incidents) != 1 || v.Latest != nil {
		t.Fatal(out.Code, len(v.CRITrend), len(v.Incidents))
	}
	if strings.Contains(out.Body.String(), "/checkout") || strings.Contains(out.Body.String(), "not-for-storage") {
		t.Fatal("raw request history")
	}
	for i, p := range v.CRITrend {
		row := p.Routes[0]
		if !p.End.Equal(end.Add(time.Duration(i+5)*time.Minute)) || row.State != "ready" || row.P95MS != 1150+i*10 || row.Matched != 1 || row.Slow != 1 || row.RouteLabel != "default" {
			t.Fatal(i, p)
		}
	}
}

func TestCRIMinuteTrendLateRowsWithoutRollingPercentile(t *testing.T) {
	end := time.Date(2026, 1, 10, 10, 0, 0, 0, time.UTC)
	dir := t.TempDir()
	var sent []string
	m := routeMonitor(t, dir, &sent)
	defer stopStream(m)
	m.cfg.window = 5 * time.Minute
	m.cfg.stream.minRequests = 20
	at := end.Add(-time.Second)
	streamWrite(t, dir, streamInput(at.Add(-time.Minute), 1500, 200)+streamInput(at, 0, 200)+payRow(at, 503)+searchRow(end), false)
	e := routeStep(t, m, end)
	a := m.journal.snapshot()
	if len(a.CRITrend) != 2 || e.CRIRoutes[0].Stream.P95MS != 1500 || e.CRIRoutes[0].Status != "incomplete" || e.CRIRoutes[1].Status != "alert" {
		t.Fatal(a.CRITrend, e.Status)
	}
	minute := a.CRITrend[1].Routes
	if minute[0].Matched != 1 || minute[0].State != "ready" || minute[0].P95MS != 0 || minute[0].Slow != 0 || minute[1].Matched != 1 || minute[1].Errors != 1 || minute[2].State != "idle" {
		t.Fatal(minute)
	}
	streamWrite(t, dir, streamInput(at.Add(-time.Minute), 1800, 200), true)
	routeStep(t, m, end.Add(5*time.Second))
	b := m.journal.snapshot()
	first := b.CRITrend[0].Routes[0]
	if len(b.CRITrend) != 2 || first.Matched != 2 || first.P95MS != 1800 || first.Slow != 2 || a.CRITrend[0].Routes[0].Matched != 1 {
		t.Fatal(first)
	}
	routeStep(t, m, end.Add(time.Minute))
	next := m.journal.snapshot().CRITrend
	if len(next) != 3 || next[2].Routes[2].Matched != 1 || next[2].Routes[0].State != "idle" {
		t.Fatal(next)
	}
}

func TestCRIMinuteTrendBlocksPartialAndStickyGap(t *testing.T) {
	end := time.Date(2026, 1, 10, 10, 0, 0, 0, time.UTC)
	dir := t.TempDir()
	var sent []string
	m := routeMonitor(t, dir, &sent)
	defer stopStream(m)
	row := streamInput(end.Add(-time.Second), 120, 200)
	streamWrite(t, dir, row+strings.TrimSuffix(row, "\n"), false)
	check := func(when time.Time, want string, n int) {
		t.Helper()
		routeStep(t, m, when)
		points := m.journal.snapshot().CRITrend
		last := points[len(points)-1]
		if last.Routes[0].State != want || last.Routes[0].Matched != n {
			t.Fatal(last)
		}
	}
	check(end, "partial", 0)
	streamWrite(t, dir, "\n", true)
	check(end, "ready", 2)
	streamWrite(t, dir, row, false)
	check(end, "history_gap", 0)
	streamWrite(t, dir, streamInput(end, 130, 200), true)
	check(end.Add(time.Minute), "history_gap", 0)
}
