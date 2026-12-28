package app

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"slices"
	"time"

	bolt "go.etcd.io/bbolt"
)

type streamMinutePoint struct {
	End    time.Time         `json:"end"`
	Routes []streamMinuteRow `json:"routes"`
}

type streamMinuteRow struct {
	RouteLabel string `json:"route_label"`
	State      string `json:"state"`
	Matched    int    `json:"matched"`
	P50MS      int    `json:"p50_ms"`
	P95MS      int    `json:"p95_ms"`
	P99MS      int    `json:"p99_ms"`
	Slow       int    `json:"slow_requests"`
	Errors     int    `json:"errors_5xx"`
}

const (
	trendBucket   = "opsagent.cri.trend.v1"
	trendMinutes  = 60
	trendMaxBytes = 128 << 10
)

// Labels follow the monitor's configured order. Unknown minutes must never
// be interpreted as measured zero latency or zero errors.
func (p streamMinutePoint) valid(labels []streamMinuteRow) bool {
	if p.End.IsZero() || p.End.Year() < 1 || p.End.Year() > 9999 || p.End != p.End.UTC().Truncate(time.Minute) ||
		len(p.Routes) < 1 || len(p.Routes) > 8 || len(p.Routes) != len(labels) {
		return false
	}
	total := 0
	for i, r := range p.Routes {
		if r.RouteLabel != labels[i].RouteLabel || !servicePattern.MatchString(r.RouteLabel) || len(r.RouteLabel) > 32 ||
			len(labels) == 1 && r.RouteLabel != "default" || i > 0 && r.RouteLabel <= p.Routes[i-1].RouteLabel {
			return false
		}
		switch r.State {
		case "ready":
			if r.Matched < 1 || r.Matched > 20_000_000-total || r.Errors < 0 || r.Errors > r.Matched || r.Slow < 0 || r.Slow > r.Matched ||
				r.P50MS < 0 || r.P50MS > r.P95MS || r.P95MS > r.P99MS || r.P99MS > 86_400_000 {
				return false
			}
			total += r.Matched
		case "idle", "empty", "stale", "catching_up", "partial", "history_gap", "unavailable":
			if r != (streamMinuteRow{RouteLabel: r.RouteLabel, State: r.State}) {
				return false
			}
		default:
			return false
		}
	}
	return true
}

// Keep sixty wall-clock minutes, not sixty observations. A late correction
// replaces just its own minute, leaving previously published snapshots intact.
func mergeStreamTrend(old, updates []streamMinutePoint) ([]streamMinutePoint, bool, error) {
	if len(updates) == 0 {
		return old, false, nil
	}
	labels := updates[0].Routes
	var latest time.Time
	if len(old) > 0 {
		latest = old[len(old)-1].End
		labels = old[0].Routes
	}
	for _, p := range updates {
		if p.End.After(latest) {
			latest = p.End
		}
	}
	earliest := latest.UTC().Truncate(time.Minute).Add(-(trendMinutes - 1) * time.Minute)
	points := make(map[time.Time]streamMinutePoint, trendMinutes)
	for _, p := range old {
		if !p.End.Before(earliest) {
			points[p.End] = p
		}
	}
	for _, p := range updates {
		p.End = p.End.UTC().Truncate(time.Minute)
		if !p.valid(labels) {
			return nil, false, errJournal
		}
		if !p.End.Before(earliest) {
			p.Routes = slices.Clone(p.Routes)
			points[p.End] = p
		}
	}
	next := make([]streamMinutePoint, 0, len(points))
	for _, p := range points {
		next = append(next, p)
	}
	slices.SortFunc(next, func(a, b streamMinutePoint) int { return a.End.Compare(b.End) })
	if slices.EqualFunc(next, old, func(a, b streamMinutePoint) bool { return a.End == b.End && slices.Equal(a.Routes, b.Routes) }) {
		return old, false, nil
	}
	return next, true, nil
}

func saveStreamTrend(tx *bolt.Tx, points []streamMinutePoint) error {
	data, err := json.Marshal(points)
	if err != nil || len(data) > trendMaxBytes {
		return errJournal
	}
	b, err := tx.CreateBucketIfNotExists([]byte(trendBucket))
	if err != nil || b.Put([]byte("points"), data) != nil {
		return errJournal
	}
	digest := sha256.Sum256(data)
	return b.Put([]byte("digest"), digest[:])
}

func loadStreamTrend(tx *bolt.Tx) ([]streamMinutePoint, error) {
	b := tx.Bucket([]byte(trendBucket))
	if b == nil {
		return nil, nil
	}
	data := b.Get([]byte("points"))
	if len(data) == 0 || len(data) > trendMaxBytes {
		return nil, errJournal
	}
	digest := sha256.Sum256(data)
	var points []streamMinutePoint
	if !bytes.Equal(b.Get([]byte("digest")), digest[:]) || json.Unmarshal(data, &points) != nil || len(points) == 0 || len(points) > trendMinutes {
		return nil, errJournal
	}
	if points[len(points)-1].End.Sub(points[0].End) >= trendMinutes*time.Minute {
		return nil, errJournal
	}
	for i, p := range points {
		if !p.valid(points[0].Routes) || i > 0 && !p.End.After(points[i-1].End) {
			return nil, errJournal
		}
	}
	// Only accept the exact schema emitted by this version, including zeros.
	canonical, err := json.Marshal(points)
	if err != nil || !bytes.Equal(data, canonical) {
		return nil, errJournal
	}
	return points, nil
}
