package app

import (
	"slices"
	"time"
)

type dependencyInterval struct {
	start, end time.Time
}

type dependencyTimeline struct {
	intervals []dependencyInterval
}

func (t *dependencyTimeline) add(start, end time.Time) {
	if start.Before(end) {
		t.intervals = append(t.intervals, dependencyInterval{start, end})
	}
}

// coveredMS counts the union of [start, end) intervals, truncating only the total.
func (t *dependencyTimeline) coveredMS() int {
	if len(t.intervals) == 0 {
		return 0
	}
	slices.SortFunc(t.intervals, func(a, b dependencyInterval) int {
		return a.start.Compare(b.start)
	})
	current := t.intervals[0]
	var total time.Duration
	for _, next := range t.intervals[1:] {
		if next.start.After(current.end) {
			total += current.end.Sub(current.start)
			current = next
		} else if next.end.After(current.end) {
			current.end = next.end
		}
	}
	total += current.end.Sub(current.start)
	return int(total.Milliseconds())
}
