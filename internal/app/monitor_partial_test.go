//go:build linux || darwin

package app

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/sky-bai/opsagent/pkg/notify"
)

func TestSharedPartialRestartAndResolution(t *testing.T) {
	dir := t.TempDir()
	var sent []string
	at := time.Date(2026, 1, 10, 10, 0, 0, 0, time.UTC)
	row := streamInput(at.Add(-time.Second), 100, 200)
	streamWrite(t, dir, row+payRow(at.Add(-time.Second), 200)+searchRow(at.Add(-time.Second))+strings.TrimSuffix(row, "\n"), false)
	// Restart between every observation, just like scheduled --once.
	step := func(offset time.Duration) incident {
		t.Helper()
		m := routeMonitor(t, dir, &sent)
		defer stopStream(m)
		return routeStep(t, m, at.Add(offset))
	}
	if e := step(0); e.Changed || e.Status != "incomplete" || len(sent) != 0 {
		t.Fatalf("first poll: changed=%v notices=%d", e.Changed, len(sent))
	}
	e := step(5 * time.Second)
	if !e.Changed || e.ID == "" || e.NotifyStatus != "sent" || len(sent) != 1 || !strings.Contains(sent[0], "末行") {
		t.Fatal(e.Status, sent)
	}
	for _, r := range e.CRIRoutes {
		if r.Changed || r.NotifyStatus != "skipped" || r.Stream.State != "partial" {
			t.Fatal(r)
		}
	}
	if e = step(10 * time.Second); e.Changed || len(sent) != 1 {
		t.Fatal("repeated notice", sent)
	}
	streamWrite(t, dir, "\n", true)
	if e = step(15 * time.Second); !e.Changed || e.Status != "ok" || len(sent) != 2 || !strings.Contains(sent[1], "补齐") {
		t.Fatal(e.Status, sent)
	}
	if e = step(20 * time.Second); e.Changed || len(sent) != 2 {
		t.Fatal("repeated completion", sent)
	}
	streamWrite(t, dir, strings.TrimSuffix(row, "\n"), true)
	step(25 * time.Second)
	if e = step(30 * time.Second); !e.Pending || len(sent) != 2 {
		t.Fatal("shared cooldown", sent)
	}
	streamWrite(t, dir, "\n", true)
	if e = step(35 * time.Second); e.Pending || len(sent) != 2 {
		t.Fatal("unexpected recovery after suppressed notice", sent)
	}
}

func TestSharedPartialDoesNotMaskGap(t *testing.T) {
	dir := t.TempDir()
	var sent []string
	m := routeMonitor(t, dir, &sent)
	defer stopStream(m)
	at := time.Date(2026, 1, 10, 10, 0, 0, 0, time.UTC)
	row := streamInput(at.Add(-time.Second), 100, 200)
	streamWrite(t, dir, row+strings.TrimSuffix(row, "\n"), false)
	routeStep(t, m, at)
	streamWrite(t, dir, strings.TrimSuffix(row, "\n"), false)
	e := routeStep(t, m, at.Add(5*time.Second))
	if e.Status != "alert" || !e.CRIRoutes[0].hasGap() || len(sent) != 1 || !strings.Contains(sent[0], "truncated") {
		t.Fatal(e.Status, sent)
	}
}

func TestSharedPartialNotificationFailure(t *testing.T) {
	dir := t.TempDir()
	var sent []string
	m := routeMonitor(t, dir, &sent)
	defer stopStream(m)
	at := time.Date(2026, 1, 10, 10, 0, 0, 0, time.UTC)
	when := at.Add(-time.Second)
	row := streamInput(when, 100, 200)
	streamWrite(t, dir, row+payRow(when, 200)+searchRow(when)+strings.TrimSuffix(row, "\n"), false)
	m.send = func(_ context.Context, _ notify.Config, msg string) error {
		sent = append(sent, msg)
		return errors.New("offline")
	}
	routeStep(t, m, at)
	e := routeStep(t, m, at.Add(5*time.Second))
	if e.NotifyStatus != "failed" || len(sent) != 1 {
		t.Fatal(e.NotifyStatus, sent)
	}
	streamWrite(t, dir, "\n", true)
	if e = routeStep(t, m, at.Add(10*time.Second)); e.Status != "ok" || len(sent) != 1 {
		t.Fatal("orphan recovery", sent)
	}
}

func TestSharedPartialCooldownAndChannel(t *testing.T) {
	dir := t.TempDir()
	var sent []string
	at := time.Date(2026, 1, 10, 10, 0, 0, 0, time.UTC)
	row := strings.TrimSuffix(streamInput(at.Add(-time.Second), 90, 200), "\n")
	m := routeMonitor(t, dir, &sent)
	defer func() { stopStream(m) }()
	m.cfg.cooldown = time.Minute
	streamWrite(t, dir, payRow(at.Add(-time.Second), 200)+searchRow(at.Add(-time.Second))+row, false)
	step := func(seconds int) incident { return routeStep(t, m, at.Add(time.Duration(seconds)*time.Second)) }
	step(0)
	if e := step(5); e.CRITailEvent != "partial" || len(sent) != 1 {
		t.Fatal(e.CRITailEvent, sent)
	}
	streamWrite(t, dir, "\n", true)
	if e := step(10); e.CRITailEvent != "complete" || len(sent) != 2 {
		t.Fatal(e.CRITailEvent, sent)
	}
	streamWrite(t, dir, row, true)
	step(15)
	if e := step(20); !e.Pending || e.OpenNotice != "" || len(sent) != 2 {
		t.Fatal(e.NotifyStatus, sent)
	}
	stopStream(m)
	m = routeMonitor(t, dir, &sent)
	m.cfg.cooldown = time.Minute
	if e := step(64); e.Changed || !e.Pending || len(sent) != 2 {
		t.Fatal(e.NotifyStatus, sent)
	}
	if e := step(65); !e.Changed || e.Pending || e.OpenNotice != "feishu" || len(sent) != 3 {
		t.Fatal(e.NotifyStatus, sent)
	}
	m.cfg.notify.Channel = "wecom"
	streamWrite(t, dir, "\n", true)
	// This timestamp falls into the next minute. Add fresh evidence so
	// unrelated stale-route notifications cannot influence the result.
	next := at.Add(30 * time.Second)
	streamWrite(t, dir, streamInput(next, 100, 200)+payRow(next, 200)+searchRow(next), true)
	if e := step(70); e.CRITailEvent != "complete" || e.NotifyStatus != "skipped" || len(sent) != 3 {
		t.Fatal(e.NotifyStatus, sent)
	}
}

func TestSharedPartialSurvivesCatchUp(t *testing.T) {
	dir := t.TempDir()
	var sent []string
	at := time.Date(2026, 1, 10, 10, 0, 0, 0, time.UTC)
	when := at.Add(-time.Second)
	row := streamInput(when, 90, 200)
	step := func(seconds int, limit int) incident {
		t.Helper()
		m := routeMonitor(t, dir, &sent)
		defer stopStream(m)
		m.cfg.stream.maxBatches = 1
		m.cfg.stream.maxBytes = limit
		return routeStep(t, m, at.Add(time.Duration(seconds)*time.Second))
	}
	streamWrite(t, dir, payRow(when, 200)+searchRow(when)+strings.TrimSuffix(row, "\n"), false)
	step(0, 1<<20)
	step(5, 1<<20)
	streamWrite(t, dir, "\n"+row, true)
	e := step(10, len(row))
	if e.CRIRoutes[0].Stream.State != "catching_up" || e.Changed || len(sent) != 1 {
		t.Fatalf("catch-up: state=%s changed=%v notifications=%d", e.CRIRoutes[0].Stream.State, e.Changed, len(sent))
	}
	if e = step(15, len(row)); e.CRITailEvent != "complete" || len(sent) != 2 || !strings.Contains(sent[1], "补齐") {
		t.Fatal(e.CRITailEvent, sent)
	}
}
