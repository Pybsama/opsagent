//go:build linux || darwin

package app

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// Decode the wire names independently. Missing lag fields must not pass for
// explicit nulls, and a zero backlog must still be visible to a consumer.
func checkTailReader(t *testing.T, args []string, size, pending int, state, checkpoint, lagStatus string, events ...time.Time) {
	t.Helper()
	raw := localOutput(t, args...)
	var row struct {
		End    int `json:"end_offset"`
		Reader struct {
			Size       int             `json:"snapshot_bytes"`
			Pending    *int            `json:"backlog_bytes"`
			State      string          `json:"state"`
			Checkpoint string          `json:"checkpoint_state"`
			Batch      int             `json:"batch"`
			Max        int             `json:"max_batches"`
			Observed   time.Time       `json:"observed_at"`
			LagStatus  string          `json:"lag_status"`
			Latest     json.RawMessage `json:"lag_ms"`
			Oldest     json.RawMessage `json:"oldest_lag_ms"`
		} `json:"reader"`
	}
	if err := json.Unmarshal([]byte(raw), &row); err != nil {
		t.Fatal(err)
	}
	r := row.Reader
	if r.Size != size || r.Pending == nil || *r.Pending != pending || row.End != size-pending ||
		r.State != state || r.Checkpoint != checkpoint || r.Batch != 1 || r.Max != 1 ||
		r.Observed.IsZero() || r.Observed.Location() != time.UTC || r.LagStatus != lagStatus {
		t.Fatal(raw)
	}
	latest, oldest := "null", "null"
	if len(events) > 0 {
		latest = strconv.FormatInt(r.Observed.Sub(events[len(events)-1]).Milliseconds(), 10)
		oldest = strconv.FormatInt(r.Observed.Sub(events[0]).Milliseconds(), 10)
	}
	if string(r.Latest) != latest || string(r.Oldest) != oldest {
		t.Fatalf("want lag_ms=%s oldest_lag_ms=%s, got %s", latest, oldest, raw)
	}
}

func writeTailFixture(t *testing.T, file, data string) {
	t.Helper()
	if err := os.WriteFile(file, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
}

func TestTailReaderBacklog(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "secret.log")
	args := []string{"tail", "--source", "outcomes", "--service", "orders-api", "--file", file,
		"--checkpoint", filepath.Join(dir, "cursor"), "--max-bytes", strconv.Itoa(len(catchupRow))}
	event := time.Date(2026, 1, 8, 9, 30, 0, 0, time.UTC)
	n := len(catchupRow)
	writeTailFixture(t, file, catchupRow+catchupRow[:7])
	checkTailReader(t, args, n+7, 7, "batch_limit", "new", "ok", event)
	checkTailReader(t, args, n+7, 7, "partial", "resumed", "empty")
	writeTailFixture(t, file, catchupRow+catchupRow)
	checkTailReader(t, args, 2*n, 0, "caught_up", "resumed", "ok", event)
	checkTailReader(t, args, 2*n, 0, "caught_up", "resumed", "empty")
	if err := os.Rename(file, file+".old"); err != nil {
		t.Fatal(err)
	}
	writeTailFixture(t, file, catchupRow[:7])
	checkTailReader(t, args, 7, 7, "partial", "reset", "empty")
	// A valid checkpoint can also point at byte zero.
	writeTailFixture(t, file, catchupRow)
	checkTailReader(t, args, n, 0, "caught_up", "resumed", "ok", event)
	writeTailFixture(t, file, "")
	checkTailReader(t, args, 0, 0, "caught_up", "reset", "empty")
}

func TestTailReaderMatchingEvents(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "secret.log")
	args := []string{"tail", "--source", "cri", "--service", "orders-api", "--file", file,
		"--checkpoint", filepath.Join(dir, "cursor"), "--method", "POST"}
	first := time.Date(2020, 1, 8, 1, 31, 0, 123456789, time.UTC)
	last := first.Add(1750 * time.Millisecond)
	line := func(at time.Time) string {
		return at.Format(time.RFC3339Nano) + criRow[strings.IndexByte(criRow, ' '):]
	}
	future := line(time.Now().Add(24 * time.Hour).UTC())
	filtered := strings.Replace(future, "POST", "GET", 1)
	// File order, filtered timestamps and HTTP duration must not dictate lag.
	data := line(last) + line(first) + filtered
	writeTailFixture(t, file, data)
	checkTailReader(t, args, len(data), 0, "caught_up", "new", "ok", first, last)
	data += filtered
	writeTailFixture(t, file, data)
	checkTailReader(t, args, len(data), 0, "caught_up", "resumed", "no_match")
	data += future
	writeTailFixture(t, file, data)
	checkTailReader(t, args, len(data), 0, "caught_up", "resumed", "future_timestamp")
}
