package app

import (
	"testing"
	"time"
)

func TestDependencyTimelineCoveredMS(t *testing.T) {
	base := time.Unix(0, 0).UTC()
	const ms = time.Millisecond
	for _, tc := range []struct {
		name  string
		spans [][2]time.Duration
		want  int
	}{
		{"empty", nil, 0},
		{"empty and reversed", [][2]time.Duration{{ms, ms}, {5 * ms, 0}}, 0},
		{"overlapping chain", [][2]time.Duration{{6 * ms, 10 * ms}, {0, 4 * ms}, {2 * ms, 7 * ms}}, 10},
		{"nested and duplicate", [][2]time.Duration{{ms, 9 * ms}, {2 * ms, 4 * ms}, {ms, 9 * ms}, {5 * ms, 8 * ms}}, 8},
		{"touching and disjoint", [][2]time.Duration{{9 * ms, 11 * ms}, {ms, 3 * ms}, {3 * ms, 5 * ms}}, 6},
		{"below one millisecond", [][2]time.Duration{{1, ms}}, 0},
		{"sum before truncating", [][2]time.Duration{{1, ms}, {2 * ms, 2*ms + 1}}, 1},
		{"overlap before truncating", [][2]time.Duration{{0, ms + 1}, {ms - 1, 2*ms - 1}}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var timeline dependencyTimeline
			for _, span := range tc.spans {
				timeline.add(base.Add(span[0]), base.Add(span[1]))
			}
			if got := timeline.coveredMS(); got != tc.want {
				t.Fatalf("coveredMS() = %d, want %d", got, tc.want)
			}
		})
	}
}

func TestDependencyTimelineLargeWindow(t *testing.T) {
	var timeline dependencyTimeline
	base := time.Unix(0, 0).UTC()
	for i := 9999; i >= 0; i-- {
		start := base.Add(time.Duration(i) * time.Millisecond)
		timeline.add(start, start.Add(500*time.Microsecond))
	}
	if got := timeline.coveredMS(); got != 5000 {
		t.Fatalf("coveredMS() = %d, want 5000", got)
	}
}
