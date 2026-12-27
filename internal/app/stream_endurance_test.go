//go:build linux || darwin

package app

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestCRIEightRouteTrendRetentionAcrossRestart(t *testing.T) {
	dir := t.TempDir()
	var sent []string
	open := func() *monitor {
		t.Helper()
		m := streamMonitor(t, dir, &sent)
		m.cfg.method, m.cfg.route = "", ""
		if err := m.cfg.stream.setRoutes("h=POST /h,g=POST /g,f=POST /f,e=POST /e,d=POST /d,c=POST /c,b=POST /b,a=POST /a"); err != nil {
			t.Fatal(err)
		}
		return m
	}
	m := open()
	defer func() { stopStream(m) }()
	ctx := context.Background()
	step := func(end time.Time, status string) {
		t.Helper()
		store, view := m.readStream(ctx, end)
		e, err := m.evaluateRoutes(ctx, end, end, store.windows, view)
		if err != nil || e.Status != status || len(e.CRIRoutes) != 8 {
			t.Fatalf("%v: status=%s routes=%d err=%v", end, e.Status, len(e.CRIRoutes), err)
		}
		for _, route := range e.CRIRoutes {
			if route.Status != status || status != "ok" && route.NotifyStatus != "sent" {
				t.Fatalf("%v: %s status=%s, want %s, notification=%s", end, route.RouteLabel, route.Status, status, route.NotifyStatus)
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
			step(end, "incomplete")
			partial := make([]streamMinuteRow, 8)
			for j, row := range point.Routes {
				partial[j] = streamMinuteRow{RouteLabel: row.RouteLabel, State: "partial"}
			}
			want[len(want)-1].Routes = partial
			check()
			stopStream(m)
			m = open()
			check()
			streamWrite(t, dir, "\n", true)
			step(end, "recovered")
			want[len(want)-1] = point
		} else {
			streamWrite(t, dir, batch.String(), true)
			step(end, "ok")
		}
		check()
	}
	stopStream(m)
	m = open()
	check()
	if len(sent) != 16 {
		t.Fatalf("got %d notifications, want one incomplete and one recovery per route", len(sent))
	}
}
