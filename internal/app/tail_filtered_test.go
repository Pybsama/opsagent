//go:build linux || darwin

package app

import (
	"encoding/json"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestTailIdleAndFilteredRequests(t *testing.T) {
	dir := t.TempDir()
	args := []string{"tail", "--source", "cri", "--service", "orders-api",
		"--file", filepath.Join(dir, "orders.log"), "--checkpoint", filepath.Join(dir, "cursor"),
		"--cri-request-message", "request.done", "--method", "POST", "--route", "/checkout", "--api-p95-ms", "2000"}
	poll := func(start, end int) *criReport {
		t.Helper()
		var batch struct {
			Start  int             `json:"start_offset"`
			End    int             `json:"end_offset"`
			Result json.RawMessage `json:"result"`
		}
		raw := localOutput(t, args...)
		if err := json.Unmarshal([]byte(raw), &batch); err != nil {
			t.Fatal(err)
		}
		if batch.Start != start || batch.End != end {
			t.Fatalf("offsets = %d..%d, want %d..%d", batch.Start, batch.End, start, end)
		}
		// An idle batch must explicitly report null, not omit the field.
		var result *criReport
		if err := json.Unmarshal(batch.Result, &result); err != nil {
			t.Fatal(err)
		}
		return result
	}

	at := time.Date(2026, 1, 8, 1, 31, 0, 0, time.UTC)
	fast := streamInput(at, 100, 200)
	streamWrite(t, dir, fast, false)
	offset := len(fast)
	if r := poll(0, offset); r == nil || r.Matched != 1 || r.P95MS != 100 {
		t.Fatalf("first request: %+v", r)
	}
	if r := poll(offset, offset); r != nil {
		t.Fatalf("idle poll: %+v", r)
	}

	// A slow request on another route advances the cursor but must not raise an alert.
	other := strings.Replace(streamInput(at.Add(time.Second), 2000, 200), "/checkout", "/cart", 1)
	streamWrite(t, dir, other, true)
	if r := poll(offset, offset+len(other)); r == nil || r.Filtered != 1 || r.Matched != 0 ||
		slices.Contains(r.Signals, latencyAtLimit) {
		t.Fatalf("filtered batch: %+v", r)
	}
	offset += len(other)

	slow := streamInput(at.Add(2*time.Second), 2000, 200)
	streamWrite(t, dir, slow, true)
	if r := poll(offset, offset+len(slow)); r == nil || r.Matched != 1 || r.Filtered != 0 ||
		!slices.Contains(r.Signals, latencyAtLimit) {
		t.Fatalf("matching slow request: %+v", r)
	}
	offset += len(slow)
	if r := poll(offset, offset); r != nil {
		t.Fatalf("replayed slow request: %+v", r)
	}
}
