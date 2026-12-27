//go:build linux || darwin

package app

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func otherRoute(at time.Time) string {
	return strings.Replace(streamInput(at, 2500, 503), "POST", "GET", 1)
}

func TestStreamIdleAndSilenceAcrossRestart(t *testing.T) {
	dir := t.TempDir()
	var sent []string
	end := time.Date(2026, 3, 4, 5, 6, 0, 0, time.UTC)
	streamWrite(t, dir, otherRoute(end.Add(-time.Second)), false)
	step := func(at time.Time) incident {
		m := streamMonitor(t, dir, &sent)
		defer stopStream(m)
		return streamStep(t, m, at)
	}
	for i := 0; i < 2; i++ {
		e := step(end.Add(time.Duration(i) * time.Second))
		v := e.Stream
		if e.Changed != (i == 0) || e.Status != "incomplete" || v.State != "idle" || v.OtherRequests != 1 || v.Matched != 0 || v.Errors != 0 || v.SlowRate != nil || len(e.Signals) > 0 || len(e.Samples) > 0 || e.LastAlert != nil || e.Pending || e.NotifyStatus != "skipped" || len(sent) > 0 {
			t.Fatal(e, v, sent)
		}
		if v.Triage == nil || !strings.Contains(v.Triage.Known, "1 条其他") || !strings.Contains(v.Triage.NextCheck, "路径") {
			t.Fatal(v.Triage)
		}
	}
	// Non-request messages must not keep the source classified as active.
	streamWrite(t, dir, strings.Replace(streamInput(end, 120, 200), "request.done", "job.done", 1), true)
	for i := 0; i < 2; i++ {
		e := step(end.Add(time.Minute + time.Duration(i)*time.Second))
		if e.Changed != (i == 0) || e.Status != "incomplete" || e.Stream.State != "empty" || e.Stream.OtherRequests != 0 || e.Stream.Triage == nil || len(sent) != 1 || !strings.Contains(sent[0], e.Stream.Triage.Known) || !strings.Contains(sent[0], "采集延迟") {
			t.Fatal(e, e.Stream, sent)
		}
	}
}

func TestStreamAlertIdleThenFreshRecovery(t *testing.T) {
	dir := t.TempDir()
	var sent []string
	end := time.Date(2026, 3, 4, 5, 6, 0, 0, time.UTC)
	streamWrite(t, dir, streamInput(end.Add(-time.Second), 1500, 200), false)
	step := func(at time.Time) incident {
		m := streamMonitor(t, dir, &sent)
		defer stopStream(m)
		return streamStep(t, m, at)
	}
	alert := step(end)
	if alert.Status != "alert" || alert.Stream.Triage == nil || !strings.Contains(alert.Stream.Triage.NextCheck, "explain-trace") || len(sent) != 1 || !strings.Contains(sent[0], alert.Stream.Triage.NextCheck) {
		t.Fatal(alert, sent)
	}
	for i := 1; i <= 6; i++ {
		at := end.Add(time.Duration(i) * time.Minute)
		streamWrite(t, dir, otherRoute(at.Add(-time.Second)), true)
		e := step(at)
		if e.Stream.State != "idle" || e.Status != "incomplete" || e.Changed != (i == 1) || e.Pending || e.OpenNotice != "feishu" || e.LastAlert == nil || !e.LastAlert.Equal(end) || len(sent) != 1 {
			t.Fatal(e, e.Stream, sent)
		}
	}
	streamWrite(t, dir, streamInput(end.Add(6*time.Minute), 100, 200), true)
	e := step(end.Add(7 * time.Minute))
	if e.Status != "recovered" || e.Stream.Matched != 1 || e.Stream.Triage != nil || len(sent) != 2 || !strings.Contains(sent[1], "恢复") {
		t.Fatal(e, sent)
	}
}

func TestStreamErrorAdviceAndGapPrecedence(t *testing.T) {
	end := time.Date(2026, 3, 4, 5, 6, 0, 0, time.UTC)
	dir := t.TempDir()
	var sent []string
	m := streamMonitor(t, dir, &sent)
	defer stopStream(m)
	at := end.Add(-time.Second)
	streamWrite(t, dir, strings.Repeat(streamInput(at, 100, 200), 19)+streamInput(at, 100, 503)+otherRoute(at), false)
	e := streamStep(t, m, end)
	v := e.Stream
	if e.Status != "alert" || v.Matched != 20 || v.Errors != 1 || v.OtherRequests != 1 || v.P95MS != 100 || v.Triage == nil || !strings.Contains(v.Triage.NextCheck, "状态码") || len(sent) != 1 || !strings.Contains(sent[0], v.Triage.NextCheck) {
		t.Fatal(e, v, sent)
	}
	streamWrite(t, dir, otherRoute(end), false)
	e = streamStep(t, m, end.Add(time.Minute))
	if !e.hasGap() || e.Stream.State != "history_gap" || e.Stream.Triage == nil || !strings.Contains(e.Stream.Triage.NextCheck, "归档") || len(sent) != 2 {
		t.Fatal(e, e.Stream, sent)
	}
}

func TestStreamTriageScopeAndLegacyEvidence(t *testing.T) {
	for _, state := range []string{"unavailable", "catching_up", "partial", "stale"} {
		e := incident{Status: "incomplete", Stream: &streamView{State: state}}
		if a := e.streamAdvice(); a == nil || a.Known == "" || a.Unknown == "" || a.NextCheck == "" {
			t.Fatal(state, a)
		}
	}
	for _, e := range []incident{{Status: "alert"}, {Status: "ok", Stream: &streamView{State: "ready"}}} {
		if e.streamAdvice() != nil {
			t.Fatal(e)
		}
	}
	var v streamView
	if err := json.Unmarshal([]byte(`{"state":"stale"}`), &v); err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(v)
	if err != nil || strings.Contains(string(b), "other_requests") || strings.Contains(string(b), "triage") {
		t.Fatal(string(b), err)
	}
}
