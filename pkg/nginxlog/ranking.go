package nginxlog

import (
	"context"
	"errors"
	"io"
	"slices"
	"strings"
)

// RouteStats identifies a configured template, never a path from the export.
type RouteStats struct {
	Template string `json:"template"`
	Requests int    `json:"requests"`
	P50MS    int    `json:"p50_ms"`
	P95MS    int    `json:"p95_ms"`
	P99MS    int    `json:"p99_ms"`
}

// RouteRanking holds validated filters in first-match order.
type RouteRanking struct {
	filters        []filter
	minimum, limit int
}

// NewRouteRanking bounds matching work per record and the size of saved reports.
func NewRouteRanking(templates []string, minimum, limit int) (*RouteRanking, error) {
	if len(templates) == 0 || len(templates) > 32 || minimum < 1 || limit < 1 || limit > 20 {
		return nil, errors.New("nginx: expected 1-32 templates, a positive sample minimum and a limit of 1-20")
	}
	ranking := &RouteRanking{minimum: minimum, limit: limit}
	for i, template := range templates {
		if template == "" || len(template) > 128 || slices.Contains(templates[:i], template) {
			return nil, errors.New("nginx: use distinct nonempty route templates of at most 128 bytes")
		}
		f, err := (Options{Route: template}).selection()
		if err != nil {
			return nil, err
		}
		ranking.filters = append(ranking.filters, f)
	}
	return ranking, nil
}

// Read calculates the regular two-window report and a ranking for the current
// window in one pass. The caller supplies an explicit end and no route filter.
// Unmatched requests still contribute to the service-wide report.
func (ranking *RouteRanking) Read(ctx context.Context, r io.Reader, opts Options) (Result, []RouteStats, error) {
	result, rows, _, err := ranking.ReadWithUnranked(ctx, r, opts)
	return result, rows, err
}

// ReadWithUnranked also returns observed routes outside the top rows, including
// small samples. An absent template has no measurements in the current window.
func (ranking *RouteRanking) ReadWithUnranked(ctx context.Context, r io.Reader, opts Options) (Result, []RouteStats, []RouteStats, error) {
	if opts.End.IsZero() || opts.Route != "" || len(ranking.filters) == 0 {
		return Result{}, nil, nil, errors.New("nginx: ranking requires configured templates, a fixed end and no route filter")
	}
	start := opts.End.Add(-opts.Duration)
	buckets := make([]bucket, len(ranking.filters))
	result, err := read(ctx, r, opts, func(rec record) {
		if rec.at.Before(start) || !rec.at.Before(opts.End) {
			return
		}
		parts := strings.Split(rec.path[1:], "/")
		for i, f := range ranking.filters {
			if f.matchesParts(parts) {
				buckets[i].add(rec.sample)
				break
			}
		}
	})
	if err != nil {
		return Result{}, nil, nil, err
	}
	rows := make([]RouteStats, 0, len(buckets))
	var unranked []RouteStats
	for i, b := range buckets {
		if len(b.values) == 0 {
			continue
		}
		w := b.window(start, opts.End)
		template := "/" + strings.Join(ranking.filters[i].route, "/")
		stats := RouteStats{template, w.Requests, w.P50MS, w.P95MS, w.P99MS}
		if w.Requests < ranking.minimum {
			unranked = append(unranked, stats)
		} else {
			rows = append(rows, stats)
		}
	}
	slices.SortFunc(rows, func(a, b RouteStats) int {
		if a.P95MS != b.P95MS {
			return b.P95MS - a.P95MS
		}
		return strings.Compare(a.Template, b.Template)
	})
	n := min(len(rows), ranking.limit)
	return result, rows[:n], append(unranked, rows[n:]...), nil
}
