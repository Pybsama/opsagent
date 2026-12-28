package app

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/sky-bai/opsagent/pkg/outcomes"
	bolt "go.etcd.io/bbolt"
)

func openOverlapStore(t *testing.T, path string) *discoveryStore {
	t.Helper()
	db, err := bolt.Open(path, 0600, nil)
	if err != nil {
		t.Fatal(err)
	}
	return &discoveryStore{
		db: db, end: time.Date(2025, 1, 1, 12, 0, 0, 0, time.UTC), width: time.Minute,
		rca: true, absolute: 1500, rules: discoveryRules{business: &outcomes.BusinessRule{}},
	}
}

func addOverlapRequest(t *testing.T, s *discoveryStore, ms int, known, failed bool) {
	t.Helper()
	if err := s.visit(outcomes.CRIRequestSample{
		At: s.end.Add(-time.Second), ID: "route", Method: "GET", Status: 200,
		DurationMS: ms, BusinessKnown: known, BusinessFailed: failed,
	}); err != nil {
		t.Fatal(err)
	}
}

func overlapRow(t *testing.T, s *discoveryStore, absolute int) discoveryRow {
	t.Helper()
	d := discoveryReport{Start: s.end.Add(-s.width), MinRequests: 20}
	if err := s.build(&d, absolute, nil); err != nil || len(d.Routes) != 1 {
		t.Fatal(d, err)
	}
	return d.Routes[0]
}

func TestDiscoveryOverlapMergeRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "history.db")
	s := openOverlapStore(t, path)
	defer func() { s.db.Close() }()
	addOverlapRequest(t, s, 1500, true, true)
	addOverlapRequest(t, s, 1499, false, false)
	addOverlapRequest(t, s, 2000, true, false)
	if err := s.Commit(nil, []byte("a")); err != nil {
		t.Fatal(err)
	}
	if err := s.db.Close(); err != nil {
		t.Fatal(err)
	}
	s = openOverlapStore(t, path)
	addOverlapRequest(t, s, 1500, true, true)
	addOverlapRequest(t, s, 1500, false, false)
	addOverlapRequest(t, s, 1000, true, true)
	addOverlapRequest(t, s, 800, true, true)
	if err := s.Commit([]byte("a"), []byte("b")); err != nil {
		t.Fatal(err)
	}
	row := overlapRow(t, s, 1500)
	want := discoveryOverlap{ThresholdMS: 1500, Slow: 4, SlowFailed: 2, SlowUnknown: 1, Failed: 4, Unknown: 2}
	if row.Overlap == nil || *row.Overlap != want || row.SlowRequests != 6 || row.Requests != 7 {
		t.Fatalf("row %+v, overlap %+v", row, row.Overlap)
	}
	if got := overlapRow(t, s, 0).Overlap; got != nil {
		t.Fatalf("reported counters at a different threshold %+v", got)
	}
}

func TestDiscoveryOverlapFallbackAndThresholdChange(t *testing.T) {
	s := openOverlapStore(t, filepath.Join(t.TempDir(), "history.db"))
	defer s.db.Close()
	s.absolute = 0
	addOverlapRequest(t, s, 1000, true, true)
	addOverlapRequest(t, s, 999, false, false)
	if err := s.Commit(nil, []byte("a")); err != nil {
		t.Fatal(err)
	}
	want := discoveryOverlap{ThresholdMS: 1000, Slow: 1, SlowFailed: 1, Failed: 1, Unknown: 1}
	if got := overlapRow(t, s, 0).Overlap; got == nil || *got != want {
		t.Fatalf("fallback %+v", got)
	}
	s.absolute = 1500
	addOverlapRequest(t, s, 1500, true, true)
	if err := s.Commit([]byte("a"), []byte("b")); err != nil {
		t.Fatal(err)
	}
	for _, threshold := range []int{0, 1500} {
		if row := overlapRow(t, s, threshold); row.Overlap != nil || row.BusinessFailures != 2 {
			t.Fatalf("merged incompatible thresholds %+v", row)
		}
	}
}

func TestDiscoveryOverlapLegacyMerge(t *testing.T) {
	s := openOverlapStore(t, filepath.Join(t.TempDir(), "history.db"))
	defer s.db.Close()
	addOverlapRequest(t, s, 1600, true, true)
	// Simulate an old slot with valid totals and illustrative samples only.
	s.delta[s.end.Add(-s.width).Unix()].Routes["route"].Joint = nil
	if err := s.Commit(nil, []byte("a")); err != nil {
		t.Fatal(err)
	}
	if row := overlapRow(t, s, 1500); row.Overlap != nil || row.BusinessFailures != 1 {
		t.Fatalf("legacy %+v", row)
	}
	addOverlapRequest(t, s, 1700, true, false)
	if err := s.Commit([]byte("a"), []byte("b")); err != nil {
		t.Fatal(err)
	}
	if row := overlapRow(t, s, 1500); row.Overlap != nil || row.SlowRequests != 2 || row.BusinessFailures != 1 {
		t.Fatalf("partial coverage %+v", row)
	}
}

func TestDiscoveryOverlapVictoriaCache(t *testing.T) {
	s := openOverlapStore(t, filepath.Join(t.TempDir(), "history.db"))
	defer s.db.Close()
	limit := 1800
	s.rules.routes = map[string]thresholdOverrides{"route": {Absolute: &limit}}
	addOverlapRequest(t, s, 1800, true, false)
	addOverlapRequest(t, s, 1799, true, true)
	if err := s.save(nil, nil); err != nil {
		t.Fatal(err)
	}
	var stats queryStats
	if state := (victoriaInput{}).read(context.Background(), s, &stats); state != "ready" || stats.CacheHits != 1 || stats.Queries != 0 {
		t.Fatal(state, stats)
	}
	want := discoveryOverlap{ThresholdMS: 1800, Slow: 1, Failed: 1}
	if got := overlapRow(t, s, 1500).Overlap; got == nil || *got != want {
		t.Fatalf("cached %+v", got)
	}
}
