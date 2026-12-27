//go:build linux || darwin

package app

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

type recoveryFixture struct {
	log, cursor string
	args        []string
}

func newRecoveryFixture(t *testing.T) recoveryFixture {
	t.Helper()
	dir := t.TempDir()
	f := recoveryFixture{log: filepath.Join(dir, "secret.log"), cursor: filepath.Join(dir, "secret.cursor")}
	f.args = []string{"tail", "--source", "outcomes", "--service", "orders-api", "--file", f.log,
		"--checkpoint", f.cursor, "--max-bytes", strconv.Itoa(len(catchupRow)), "--archive-prefix", "archive-"}
	return f
}

// Each row has the same byte length. The timestamp identifies the record even
// when multiple generations share the same offset and response status.
func recoveryRow(seq int) string {
	return strings.Replace(catchupRow, "09:30:00", fmt.Sprintf("09:30:%02d", seq), 1)
}

func (f recoveryFixture) rotate(t *testing.T, name, data string) {
	t.Helper()
	if err := os.Rename(f.log, filepath.Join(filepath.Dir(f.log), name)); err != nil {
		t.Fatal(err)
	}
	writeTailFixture(t, f.log, data)
}

func (f recoveryFixture) read(t *testing.T, role string, offset, seq int, reason string) {
	t.Helper()
	raw := localOutput(t, f.args...)
	var report struct {
		Start  int `json:"start_offset"`
		End    int `json:"end_offset"`
		Reader struct {
			Role       string `json:"file_role"`
			Pending    int    `json:"pending_files"`
			State      string `json:"state"`
			HistoryGap *bool  `json:"history_gap"`
			Reason     string `json:"gap_reason"`
		} `json:"reader"`
		Result *struct {
			Start   string `json:"start"`
			Matched int    `json:"matched"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(raw), &report); err != nil {
		t.Fatal(err)
	}
	r := report.Reader
	start := offset * len(catchupRow)
	if report.Start != start || r.Role != role || r.HistoryGap == nil || *r.HistoryGap != (reason != "") || r.Reason != reason {
		t.Fatalf("want %s at %d with reason %q, got %s", role, start, reason, raw)
	}
	if role == "archive" && (r.Pending == 0 || r.State != "batch_limit") {
		t.Fatalf("archive scan reported no further work: %s", raw)
	}
	if seq == 0 {
		if report.Result != nil || report.End != start {
			t.Fatalf("expected empty restart: %s", raw)
		}
		return
	}
	if report.End != start+len(catchupRow) || report.Result == nil || report.Result.Matched != 1 ||
		report.Result.Start != fmt.Sprintf("2026-01-08T09:30:%02dZ", seq) {
		t.Fatalf("wrong row, want %d: %s", seq, raw)
	}
}

func TestTailRecoveryAcrossGenerations(t *testing.T) {
	f := newRecoveryFixture(t)
	// Ignore files that predate the first observation of the active path.
	writeTailFixture(t, filepath.Join(filepath.Dir(f.log), "archive-8"), recoveryRow(50))
	writeTailFixture(t, f.log, recoveryRow(1)+recoveryRow(2)+recoveryRow(3))
	f.read(t, "active", 0, 1, "")
	f.rotate(t, "archive-9", recoveryRow(4)+recoveryRow(5))
	f.rotate(t, "archive-10", recoveryRow(6))
	// Each call starts a fresh CLI. Numeric order must survive restarts even
	// when a further rotation happens before the first archive is drained.
	f.read(t, "archive", 1, 2, "")
	f.rotate(t, "archive-11", recoveryRow(7))
	f.read(t, "archive", 2, 3, "")
	f.read(t, "archive", 0, 4, "")
	f.read(t, "archive", 1, 5, "")
	f.read(t, "archive", 0, 6, "")
	f.read(t, "active", 0, 7, "")
	f.read(t, "active", 1, 0, "")
}

func TestTailRecoveryDescending(t *testing.T) {
	f := newRecoveryFixture(t)
	f.args = append(f.args, "--archive-order", "desc")
	writeTailFixture(t, f.log, recoveryRow(1)+recoveryRow(2))
	f.read(t, "active", 0, 1, "")
	// Conventional logrotate order. The newest archive is always number 1.
	f.rotate(t, "archive-2", recoveryRow(3))
	f.rotate(t, "archive-1", recoveryRow(4))
	f.read(t, "archive", 1, 2, "")
	f.read(t, "archive", 0, 3, "")
	f.read(t, "active", 0, 4, "")
	f.read(t, "active", 1, 0, "")
}

func TestTailRecoveryStickyGap(t *testing.T) {
	for _, reason := range []string{"missing_archive", "truncated"} {
		t.Run(reason, func(t *testing.T) {
			f := newRecoveryFixture(t)
			writeTailFixture(t, f.log, recoveryRow(1)+recoveryRow(2)+recoveryRow(3))
			f.read(t, "active", 0, 1, "")
			f.read(t, "active", 1, 2, "")
			if reason == "missing_archive" {
				// Keep the old inode allocated outside the configured family.
				f.rotate(t, "unrelated-1", recoveryRow(4))
			} else {
				writeTailFixture(t, f.log, recoveryRow(4))
			}
			f.read(t, "active", 0, 4, reason)
			f.read(t, "active", 1, 0, reason)
			f.rotate(t, "archive-1", recoveryRow(5))
			f.read(t, "active", 0, 5, reason)
		})
	}
}

type cancelOnRecoveryWrite struct{ cancel context.CancelFunc }

func (w cancelOnRecoveryWrite) Write(data []byte) (int, error) {
	w.cancel()
	return len(data), nil
}

func TestTailRecoveryInterrupted(t *testing.T) {
	f := newRecoveryFixture(t)
	writeTailFixture(t, f.log, recoveryRow(1)+recoveryRow(2))
	f.read(t, "active", 0, 1, "")
	f.rotate(t, "archive-1", recoveryRow(3))
	before, err := os.ReadFile(f.cursor)
	if err != nil {
		t.Fatal(err)
	}
	if err := Run(context.Background(), f.args, shortTailWriter{}); err == nil {
		t.Fatal("short write accepted")
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	w := cancelOnRecoveryWrite{cancel: cancel}
	if err := Run(ctx, f.args, &w); err != nil || ctx.Err() == nil {
		t.Fatalf("emit cancellation: %v", err)
	}
	if after, err := os.ReadFile(f.cursor); err != nil || !bytes.Equal(before, after) {
		t.Fatal("interrupted batch changed the checkpoint")
	}
	f.read(t, "archive", 1, 2, "")
	f.read(t, "active", 0, 3, "")
}

func TestTailRecoveryScope(t *testing.T) {
	f := newRecoveryFixture(t)
	writeTailFixture(t, f.log, recoveryRow(1))
	base := f.args[: len(f.args)-2 : len(f.args)-2]
	reject := func(args []string) {
		t.Helper()
		var output bytes.Buffer
		if err := Run(context.Background(), args, &output); err == nil || output.Len() != 0 || strings.Contains(err.Error(), "secret") {
			t.Fatalf("unsafe archive selection: %v", err)
		}
	}
	for _, prefix := range []string{"", "../secret-", "/secret-", "secret/sub-", "*"} {
		reject(append(base, "--archive-prefix", prefix))
	}
	reject(append(f.args, "--archive-prefix", "other-"))
	reject(append(base, "--archive-order", "asc"))
	reject(append(f.args, "--archive-order", "unknown"))
	f.read(t, "active", 0, 1, "")
	reject(base)
	reject(append(base, "--archive-prefix", "other-"))
	reject(append(f.args, "--archive-order", "desc"))
	f.read(t, "active", 1, 0, "")
}

func TestTailRecoveryArchiveGaps(t *testing.T) {
	t.Run("missing generation", func(t *testing.T) {
		f := newRecoveryFixture(t)
		writeTailFixture(t, f.log, recoveryRow(1))
		f.read(t, "active", 0, 1, "")
		f.rotate(t, "archive-1", recoveryRow(3))
		f.rotate(t, "archive-3", recoveryRow(4))
		f.read(t, "archive", 0, 3, "archive_sequence")
		f.read(t, "active", 0, 4, "archive_sequence")
		f.read(t, "active", 1, 0, "archive_sequence")
	})
	t.Run("unfinished last line", func(t *testing.T) {
		f := newRecoveryFixture(t)
		writeTailFixture(t, f.log, recoveryRow(1)+recoveryRow(2)[:10])
		f.read(t, "active", 0, 1, "")
		f.rotate(t, "archive-1", recoveryRow(3))
		f.read(t, "active", 0, 3, "partial_archive")
		f.read(t, "active", 1, 0, "partial_archive")
	})
}
