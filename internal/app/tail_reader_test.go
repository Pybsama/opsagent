package app

import (
	"testing"
	"time"

	"github.com/sky-bai/opsagent/internal/logcursor"
	"github.com/sky-bai/opsagent/pkg/outcomes"
)

func TestTailReaderClockBoundaries(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 100, time.UTC)
	for _, tt := range []struct {
		age  time.Duration
		want int64
	}{
		{0, 0},
		{time.Millisecond - time.Nanosecond, 0},
		{time.Millisecond, 1},
		{1200 * time.Millisecond, 1200},
	} {
		latest := now.Add(-tt.age)
		oldest := time.Date(1600, 1, 1, 0, 0, 0, 100, time.UTC)
		r := outcomes.Result{Lines: 2, Matched: 2, Start: oldest, End: latest.Add(time.Nanosecond)}
		m := readerMetrics(logcursor.Batch{}, 1, 1, r, now)
		if m.LagStatus != "ok" || m.LagMS == nil || *m.LagMS != tt.want ||
			m.OldestLagMS == nil || *m.OldestLagMS != now.UnixMilli()-oldest.UnixMilli() {
			t.Fatalf("age=%v: incorrect event age or exclusive end conversion", tt.age)
		}
	}
	r := outcomes.Result{Lines: 2, Matched: 2, Start: now, End: now.Add(2 * time.Nanosecond)}
	m := readerMetrics(logcursor.Batch{}, 1, 1, r, now)
	if m.LagStatus != "future_timestamp" || m.LagMS != nil || m.OldestLagMS != nil {
		t.Fatal("future timestamp was silently rounded down")
	}
}
