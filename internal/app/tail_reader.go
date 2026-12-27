package app

import (
	"time"

	"github.com/sky-bai/opsagent/internal/logcursor"
	"github.com/sky-bai/opsagent/pkg/outcomes"
)

// Snapshot progress and event age have different clocks. The checkpoint
// describes the input cursor only: this report precedes the next commit.
type tailReaderMetrics struct {
	SnapshotBytes   int64     `json:"snapshot_bytes"`
	BacklogBytes    int64     `json:"backlog_bytes"`
	State           string    `json:"state"`
	Batch           int       `json:"batch"`
	MaxBatches      int       `json:"max_batches"`
	CheckpointState string    `json:"checkpoint_state"`
	ObservedAt      time.Time `json:"observed_at"`
	LagMS           *int64    `json:"lag_ms"`
	OldestLagMS     *int64    `json:"oldest_lag_ms"`
	LagStatus       string    `json:"lag_status"`
	FileRole        string    `json:"file_role,omitempty"`
	PendingFiles    int       `json:"pending_files,omitempty"`
	HistoryGap      *bool     `json:"history_gap,omitempty"`
	GapReason       string    `json:"gap_reason,omitempty"`
}

func readerMetrics(b logcursor.Batch, batch, limit int, result outcomes.Result, now time.Time) tailReaderMetrics {
	m := tailReaderMetrics{
		SnapshotBytes: b.SnapshotBytes, BacklogBytes: b.SnapshotBytes - b.End,
		Batch: batch, MaxBatches: limit, ObservedAt: now,
	}
	if b.FileRole != "" {
		gap := b.HistoryGap != ""
		m.FileRole, m.PendingFiles = b.FileRole, b.PendingFiles
		m.HistoryGap, m.GapReason = &gap, b.HistoryGap
	}
	switch {
	case b.Partial && b.PendingFiles == 0:
		m.State = "partial"
	case (b.More || b.PendingFiles > 0) && batch >= limit:
		m.State = "batch_limit"
	case b.More || b.PendingFiles > 0:
		m.State = "catching_up"
	default:
		m.State = "caught_up"
	}
	switch {
	case b.Gap != "":
		m.CheckpointState = "reset"
	case b.HasCheckpoint:
		m.CheckpointState = "resumed"
	default:
		m.CheckpointState = "new"
	}

	// Batch windows are [earliest, latest + 1ns), independent of file order.
	latest := result.End.Add(-time.Nanosecond)
	switch {
	case result.Lines == 0:
		m.LagStatus = "empty"
	case result.Matched == 0:
		m.LagStatus = "no_match"
	case latest.After(now):
		m.LagStatus = "future_timestamp"
	default:
		m.LagStatus = "ok"
		m.LagMS = elapsedMillis(now, latest)
		m.OldestLagMS = elapsedMillis(now, result.Start)
	}
	return m
}

// Event ages can exceed time.Duration's range on historical exports. Borrow
// before truncating so sub-millisecond gaps across a second stay zero.
func elapsedMillis(now, event time.Time) *int64 {
	seconds := now.Unix() - event.Unix()
	ns := now.Nanosecond() - event.Nanosecond()
	if ns < 0 {
		seconds--
		ns += int(time.Second)
	}
	ms := seconds*1000 + int64(ns)/int64(time.Millisecond)
	return &ms
}
