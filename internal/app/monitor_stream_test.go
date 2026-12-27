//go:build linux || darwin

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
	"strings"
	"testing"
	"time"

	"github.com/sky-bai/opsagent/pkg/notify"
	bolt "go.etcd.io/bbolt"
)

func streamInput(at time.Time, ms, status int) string {
	return fmt.Sprintf(`%s stdout F {"message":"request.done","method":"POST","path":"/checkout","duration":%d,"status":%d,"trace":"not-for-storage"}`+"\n",
		at.Format(time.RFC3339), ms, status)
}

func streamArgs(dir string) []string {
	return []string{"--live", "--once", "--service", "orders-api", "--cri-follow", "--cri-file", filepath.Join(dir, "orders.log"),
		"--archive-prefix", "archive-", "--method", "POST", "--route", "/checkout", "--cri-request-message", "request.done",
		"--api-p95-ms", "1000", "--history", filepath.Join(dir, "history.db")}
}

func streamWrite(t *testing.T, dir, text string, appendOnly bool) {
	t.Helper()
	mode := os.O_CREATE | os.O_WRONLY | os.O_TRUNC
	if appendOnly {
		mode = os.O_CREATE | os.O_WRONLY | os.O_APPEND
	}
	f, err := os.OpenFile(filepath.Join(dir, "orders.log"), mode, 0600)
	if err != nil {
		t.Fatal(err)
	}
	_, err = io.WriteString(f, text)
	if closeErr := f.Close(); err != nil || closeErr != nil {
		t.Fatal(err, closeErr)
	}
}

func streamRun(t *testing.T, dir string, incomplete bool, extra ...string) incident {
	t.Helper()
	var out bytes.Buffer
	var e incident
	args := append(streamArgs(dir), extra...)
	err := Run(context.Background(), append([]string{"monitor"}, args...), &out)
	if (err != nil) != incomplete || json.Unmarshal(out.Bytes(), &e) != nil || e.Stream == nil ||
		strings.Contains(out.String(), "not-for-storage") || strings.Contains(out.String(), dir) {
		t.Fatalf("unexpected stream report %v %s", err, out.String())
	}
	return e
}

func TestMonitorStreamCLI(t *testing.T) {
	dir := t.TempDir()
	args := streamArgs(dir)
	parse := func(args []string) (monitorConfig, error) {
		return parseMonitor(context.Background(), args, io.Discard)
	}
	c, err := parse(args)
	if err != nil || c.every != 5*time.Second || c.stream.order != "asc" {
		t.Fatal(c, err)
	}
	for _, extra := range [][]string{{"--max-batches", "9"}, {"--max-bytes", "0"}, {"--archive-order", "sideways"}, {"--sources", "redis"}, {"--cri-follow=false"}, {"--demo"}} {
		if _, err := parse(append(args, extra...)); err == nil {
			t.Fatal(extra)
		}
	}
	for _, field := range []string{"--history", "--archive-prefix", "--method", "--route", "--api-p95-ms"} {
		a := append([]string(nil), args...)
		for i, x := range a {
			if x == field {
				a = append(a[:i], a[i+2:]...)
				break
			}
		}
		if _, err := parse(a); err == nil {
			t.Fatal(field)
		}
	}
}

// These two CLI tests use the actual UTC clock across several --once
// processes. Avoid constructing a fixture at the very end of a minute.
func streamMinute() time.Time {
	now := time.Now().UTC()
	boundary := now.Truncate(time.Minute).Add(time.Minute)
	if boundary.Sub(now) < 3*time.Second {
		time.Sleep(time.Until(boundary))
	}
	return time.Now().UTC().Truncate(time.Minute)
}

func TestMonitorStreamRestartAndBacklog(t *testing.T) {
	dir := t.TempDir()
	end := streamMinute()
	at := end.Add(-time.Second)
	// The first batch has exactly 19 fast requests.
	fast := streamInput(at, 100, 200)
	slow := streamInput(at, 1000, 503)
	streamWrite(t, dir, strings.Repeat(fast, 19)+slow, false)
	budget := fmt.Sprint(19 * len(fast))
	first := streamRun(t, dir, true, "--max-batches", "1", "--max-bytes", budget)
	if first.Status != "incomplete" || first.Stream.State != "catching_up" || first.Stream.BacklogBytes != int64(len(slow)) || len(first.Samples) != 0 {
		t.Fatal(first)
	}
	e := streamRun(t, dir, false)
	v := e.Stream
	if e.Status != "alert" || v.Matched != 20 || v.P95MS != 100 || v.Slow != 1 || v.Errors != 1 ||
		v.SlowRate == nil || *v.SlowRate != .05 || v.ErrorRate == nil || *v.ErrorRate != .05 || len(e.Signals) != 1 || !strings.Contains(e.Signals[0], "5xx") {
		t.Fatal(e, v)
	}
	// Reopening with an unchanged cursor must not add the same rows twice.
	if again := streamRun(t, dir, false); again.Changed || again.Stream.Matched != 20 {
		t.Fatal(again)
	}
	db, err := os.ReadFile(filepath.Join(dir, "history.db"))
	if err != nil || bytes.Contains(db, []byte("not-for-storage")) || bytes.Contains(db, []byte("/checkout")) || bytes.Contains(db, []byte(dir)) {
		t.Fatal("unexpected retained data", err)
	}
	if err := Run(context.Background(), append([]string{"monitor"}, append(streamArgs(dir), "--archive-order", "desc")...), io.Discard); err == nil {
		t.Fatal("scope changed")
	}
}

func TestMonitorStreamPartialAndInvalidBatch(t *testing.T) {
	dir := t.TempDir()
	at := streamMinute().Add(-time.Second)
	row := streamInput(at, 110, 200)
	streamWrite(t, dir, row+row[:24], false)
	e := streamRun(t, dir, true)
	if e.Stream.State != "partial" || e.Stream.HistoryGap || e.Status != "incomplete" {
		t.Fatal(e)
	}
	streamWrite(t, dir, row[24:], true)
	if e = streamRun(t, dir, false); e.Stream.Matched != 2 || e.Stream.HistoryGap {
		t.Fatal(e)
	}
	streamWrite(t, dir, "invalid not-for-storage\n", true)
	if e = streamRun(t, dir, true); e.Status != "incomplete" || e.Stream.State != "unavailable" {
		t.Fatal(e)
	}
	// Repair only the uncommitted suffix. No repeated committed rows.
	if err := os.Truncate(filepath.Join(dir, "orders.log"), int64(2*len(row))); err != nil {
		t.Fatal(err)
	}
	streamWrite(t, dir, row, true)
	// The repaired row is still from the pre-interruption minute.
	if e = streamRun(t, dir, true); e.Stream.Matched != 3 || e.Stream.HistoryGap || e.Status != "incomplete" {
		t.Fatal(e)
	}
}

func streamMonitor(t *testing.T, dir string, sent *[]string) *monitor {
	t.Helper()
	cfg, err := parseMonitor(context.Background(), streamArgs(dir), io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	j, err := openJournal(cfg.history, "stream-test", false, false)
	if err != nil {
		t.Fatal(err)
	}
	cfg.notify.Channel = "feishu"
	m := &monitor{cfg: cfg, reg: builtins, journal: j, send: func(_ context.Context, _ notify.Config, msg string) error {
		if strings.Contains(msg, dir) || strings.Contains(msg, "/checkout") || strings.Contains(msg, "not-for-storage") {
			t.Fatal("raw data in notification")
		}
		*sent = append(*sent, msg)
		return nil
	}}
	return m
}

func stopStream(m *monitor) { m.session.Close(); m.journal.close() }

func streamStep(t *testing.T, m *monitor, at time.Time) incident {
	t.Helper()
	ctx := context.Background()
	samples, missing, v := m.streamRound(ctx, at.UTC().Truncate(time.Minute))
	e, err := m.evaluateRound(ctx, at, samples, missing, v)
	if err != nil {
		t.Fatal(err)
	}
	return e
}

func TestMonitorStreamAlertStaleAndRecovery(t *testing.T) {
	dir := t.TempDir()
	var sent []string
	m := streamMonitor(t, dir, &sent)
	defer stopStream(m)
	end := time.Date(2026, 1, 10, 10, 0, 0, 0, time.UTC)
	streamWrite(t, dir, streamInput(end.Add(-time.Minute), 1500, 200)+streamInput(end, 90, 200), false)
	e := streamStep(t, m, end)
	if e.Status != "alert" || e.Stream.Matched != 1 || len(sent) != 1 || !strings.Contains(sent[0], "P95 1500 ms") {
		t.Fatal(e, sent)
	}
	if e = streamStep(t, m, end.Add(time.Minute)); e.Status != "alert" || e.Stream.Matched != 2 || e.Changed {
		t.Fatal(e)
	}
	if e = streamStep(t, m, end.Add(2*time.Minute)); e.Status != "incomplete" || e.Stream.State != "stale" || len(sent) != 1 {
		t.Fatal(e, sent)
	}
	if e = streamStep(t, m, end.Add(6*time.Minute)); e.Status != "incomplete" || e.Stream.State != "empty" || e.Stream.ErrorRate != nil {
		t.Fatal(e)
	}
	streamWrite(t, dir, streamInput(end.Add(6*time.Minute), 100, 200), true)
	if e = streamStep(t, m, end.Add(7*time.Minute)); e.Status != "recovered" || e.Stream.Matched != 1 || len(sent) != 2 || !strings.Contains(sent[1], "恢复") {
		t.Fatal(e, sent)
	}
	rec := httptest.NewRecorder()
	m.journal.handler("localhost").ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "http://localhost/api/incidents", nil))
	var view incidentView
	if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &view) != nil || view.Latest == nil || view.Latest.Stream.P95MS != 100 || len(view.Incidents) != 3 ||
		view.Incidents[2].Stream.Slow != 1 || strings.Contains(rec.Body.String(), "not-for-storage") {
		t.Fatal(rec.Body.String())
	}
}

func TestMonitorStreamGapOnceAcrossRestart(t *testing.T) {
	for _, reason := range []string{"truncated", "missing_archive"} {
		t.Run(reason, func(t *testing.T) {
			dir := t.TempDir()
			var sent []string
			end := time.Date(2026, 1, 10, 10, 0, 0, 0, time.UTC)
			row := streamInput(end.Add(-time.Second), 2000, 200)
			streamWrite(t, dir, row+row, false)
			m := streamMonitor(t, dir, &sent)
			_ = streamStep(t, m, end)
			stopStream(m)
			if reason == "missing_archive" {
				if err := os.Rename(filepath.Join(dir, "orders.log"), filepath.Join(dir, "untracked")); err != nil {
					t.Fatal(err)
				}
			}
			streamWrite(t, dir, streamInput(end.Add(-time.Second), 100, 200), false)
			m = streamMonitor(t, dir, &sent)
			e := streamStep(t, m, end.Add(time.Second))
			stopStream(m)
			if !e.Changed || !e.hasGap() || e.Status != "alert" || e.Stream.GapReason != reason || len(sent) != 2 || !strings.Contains(sent[1], reason) {
				t.Fatal(e, e.Stream, sent)
			}
			m = streamMonitor(t, dir, &sent)
			defer stopStream(m)
			if e = streamStep(t, m, end.Add(time.Hour)); e.Changed || !e.hasGap() || len(sent) != 2 {
				t.Fatal(e, sent)
			}
			if err := os.Remove(filepath.Join(dir, "orders.log")); err != nil {
				t.Fatal(err)
			}
			if e = streamStep(t, m, end.Add(2*time.Hour)); e.Changed || !e.hasGap() || len(sent) != 2 {
				t.Fatal(e, sent)
			}
		})
	}
}

func TestMonitorStreamRenameAndAtomicity(t *testing.T) {
	dir := t.TempDir()
	end := time.Date(2026, 1, 10, 10, 0, 0, 0, time.UTC)
	row := streamInput(end.Add(-time.Second), 90, 200)
	var sent []string
	m := streamMonitor(t, dir, &sent)
	defer stopStream(m)
	streamWrite(t, dir, row, false)
	e := streamStep(t, m, end)
	if e.Status != "ok" {
		t.Fatal(e)
	}
	streamWrite(t, dir, row, true)
	if err := os.Rename(filepath.Join(dir, "orders.log"), filepath.Join(dir, "archive-1")); err != nil {
		t.Fatal(err)
	}
	streamWrite(t, dir, row, false)
	if e = streamStep(t, m, end); e.Status != "ok" || e.Stream.Matched != 3 || e.hasGap() || len(sent) > 0 {
		t.Fatal(e)
	}
	store := &streamStore{db: m.journal.db}
	cursor, err := store.Load()
	if err != nil || len(cursor) == 0 {
		t.Fatal(err)
	}
	streamWrite(t, dir, row, true)
	if e = streamStep(t, m, end); e.Stream.Matched != 4 {
		t.Fatal(e)
	}
	if store.Commit(cursor, cursor) == nil {
		t.Fatal("accepted stale cursor")
	}
	if err := m.journal.db.Update(func(tx *bolt.Tx) error {
		return tx.Bucket([]byte(streamBucket)).Put([]byte("window"), []byte("{}"))
	}); err != nil {
		t.Fatal(err)
	}
	if e = streamStep(t, m, end); e.Status != "incomplete" || e.Stream.State != "unavailable" {
		t.Fatal(e)
	}
}

func TestMonitorStreamCannotRecoverFromCachedMinute(t *testing.T) {
	dir := t.TempDir()
	var sent []string
	m := streamMonitor(t, dir, &sent)
	defer stopStream(m)
	end := time.Date(2026, 1, 10, 10, 0, 0, 0, time.UTC)
	row := streamInput(end.Add(-time.Second), 110, 200)
	streamWrite(t, dir, row, false)
	if e := streamStep(t, m, end); e.Status != "ok" {
		t.Fatal(e)
	}
	src, hold := filepath.Join(dir, "orders.log"), filepath.Join(dir, "paused")
	if err := os.Rename(src, hold); err != nil {
		t.Fatal(err)
	}
	if e := streamStep(t, m, end.Add(time.Second)); e.Status != "incomplete" {
		t.Fatal(e)
	}
	if err := os.Rename(hold, src); err != nil {
		t.Fatal(err)
	}
	for i := 2; i <= 3; i++ {
		if e := streamStep(t, m, end.Add(time.Duration(i)*time.Second)); e.Status != "incomplete" || len(sent) != 1 {
			t.Fatalf("cached row cleared a missing source: %s, notices=%d", e.Status, len(sent))
		}
	}
	streamWrite(t, dir, streamInput(end.Add(time.Second), 99, 200), true)
	if e := streamStep(t, m, end.Add(time.Minute)); e.Status != "recovered" || len(sent) != 2 {
		t.Fatal(e, sent)
	}
}

func TestMonitorStreamGapOnMalformedReplacement(t *testing.T) {
	dir := t.TempDir()
	end := time.Date(2026, 1, 10, 10, 0, 0, 0, time.UTC)
	row := streamInput(end.Add(-time.Second), 90, 200)
	var sent []string
	step := func() incident {
		m := streamMonitor(t, dir, &sent)
		defer stopStream(m)
		return streamStep(t, m, end)
	}
	streamWrite(t, dir, row+row, false)
	if step().Status != "ok" {
		t.Fatal("expected an initial sample")
	}
	streamWrite(t, dir, "invalid\n", false)
	if e := step(); !e.hasGap() || e.Stream.GapReason != "truncated" || len(sent) != 1 {
		t.Fatal(e, sent)
	}
	streamWrite(t, dir, row+row+row, false)
	if e := step(); !e.hasGap() || e.Changed || len(sent) != 1 || e.Stream.Matched != 3 {
		t.Fatal(e, sent)
	}
}

func TestMonitorStreamRestartDuringInterruption(t *testing.T) {
	dir := t.TempDir()
	end := time.Date(2026, 1, 10, 10, 0, 0, 0, time.UTC)
	row := streamInput(end.Add(-time.Second), 90, 200)
	var sent []string
	step := func() incident {
		m := streamMonitor(t, dir, &sent)
		defer stopStream(m)
		return streamStep(t, m, end)
	}
	streamWrite(t, dir, row, false)
	if step().Status != "ok" {
		t.Fatal("expected an initial sample")
	}
	streamWrite(t, dir, row[:21], true)
	if step().Stream.State != "partial" {
		t.Fatal("expected a partial row")
	}
	src, hold := filepath.Join(dir, "orders.log"), filepath.Join(dir, "paused")
	if err := os.Rename(src, hold); err != nil {
		t.Fatal(err)
	}
	if step().Stream.State != "unavailable" {
		t.Fatal("missing file")
	}
	if err := os.Rename(hold, src); err != nil {
		t.Fatal(err)
	}
	streamWrite(t, dir, strings.Replace(row[21:], "POST", "GET", 1), true)
	if e := step(); e.Status != "incomplete" || e.Stream.State != "stale" || len(sent) != 1 {
		t.Fatal(e, sent)
	}
}
