package app

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sky-bai/opsagent/pkg/outcomes"
	bolt "go.etcd.io/bbolt"
)

func TestDiscoverySamplesTiesAndOverlap(t *testing.T) {
	rows := []requestEvidence{
		{100, 503, "failure"}, {100, 502, "unknown"}, {100, 200, "success"},
		{100, 200, "unknown"}, {100, 409, "failure"}, {100, 409, "failure"},
	}
	want := []requestEvidence{{100, 200, "success"}, {100, 409, "failure"}, {100, 502, "unknown"}}
	for range 2 {
		var h discoveryHistogram
		for _, e := range rows {
			h.keepSample(e)
		}
		if !slices.Equal(h.Samples, want) {
			t.Fatal(h.Samples)
		}
		winner := requestEvidence{101, 500, "failure"}
		h.keepSample(winner)
		h.keepSample(winner)
		if !slices.Equal(h.Samples, []requestEvidence{winner}) {
			t.Fatal(h.Samples)
		}
		slices.Reverse(rows)
	}
}

func readEvidenceSlot(t *testing.T, s *discoveryStore) *discoverySlot {
	t.Helper()
	var slot *discoverySlot
	err := s.db.View(func(tx *bolt.Tx) error {
		var err error
		slot, err = loadSlot(tx.Bucket([]byte(discoveryBucket)), s.end.Add(-s.width).Unix())
		return err
	})
	if err != nil || slot == nil {
		t.Fatal("load evidence", err)
	}
	return slot
}

func TestDiscoverySamplesIncrementalRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "history.db")
	end := time.Date(2025, 1, 1, 12, 0, 0, 0, time.UTC)
	open := func() *discoveryStore {
		db, err := bolt.Open(path, 0600, nil)
		if err != nil {
			t.Fatal(err)
		}
		return &discoveryStore{db: db, end: end, width: time.Minute, rca: true}
	}
	s := open()
	defer func() { s.db.Close() }()
	add := func(ms, status int, known, failed bool) {
		t.Helper()
		if err := s.visit(outcomes.CRIRequestSample{At: end.Add(-time.Second), ID: "route", Method: "GET",
			DurationMS: ms, Status: status, BusinessKnown: known, BusinessFailed: failed}); err != nil {
			t.Fatal(err)
		}
	}
	add(800, 503, false, false)
	add(500, 200, true, true)
	add(400, 504, true, true)
	if err := s.Commit(nil, []byte("a")); err != nil {
		t.Fatal(err)
	}
	if err := s.db.Close(); err != nil {
		t.Fatal(err)
	}
	s = open()
	add(900, 200, true, false)
	add(700, 200, true, true)
	add(600, 502, false, false)
	if err := s.Commit([]byte("a"), []byte("b")); err != nil {
		t.Fatal(err)
	}
	h := readEvidenceSlot(t, s).Routes["route"]
	want := []requestEvidence{{900, 200, "success"}, {800, 503, "unknown"}, {700, 200, "failure"}}
	if !slices.Equal(h.Samples, want) || h.Requests != 6 || h.Errors != 3 || h.Known != 4 || h.Failures != 3 || h.Failed200 != 2 {
		t.Fatalf("%+v", h)
	}
}

func TestDiscoverySamplesCacheAndPrivacy(t *testing.T) {
	const line = `2025-01-01T11:59:59Z stdout F {"service":"labels","method":"GET","route":"/private/123?secret","duration_ms":0,"status":200,"code":987654,"trace_id":"secret"}`
	for _, enabled := range []bool{false, true} {
		j, err := openJournal(filepath.Join(t.TempDir(), "history.db"), "test", false, false)
		if err != nil {
			t.Fatal(err)
		}
		defer j.close()
		s := discoveryStore{db: j.db, end: time.Date(2025, 1, 1, 12, 0, 0, 0, time.UTC), width: time.Minute, rca: enabled}
		if err := outcomes.ScanCRIRequests(context.Background(), strings.NewReader(line), "labels", "", s.visit); err != nil {
			t.Fatal(err)
		}
		if err := s.save(nil, nil); err != nil {
			t.Fatal(err)
		}
		var stats queryStats
		if state := (victoriaInput{}).read(context.Background(), &s, &stats); state != "ready" || stats.CacheHits != 1 || stats.Queries != 0 {
			t.Fatal(state, stats)
		}
		slot := readEvidenceSlot(t, &s)
		if len(slot.Routes) != 1 {
			t.Fatal("expected one cached route")
		}
		if err := s.db.View(func(tx *bolt.Tx) error {
			raw := tx.Bucket([]byte(discoveryBucket)).Get(slotKey(s.end.Add(-s.width).Unix()))
			if bytes.Contains(raw, []byte(`"Samples"`)) != enabled {
				t.Error("unexpected evidence field")
			}
			for _, forbidden := range []string{"private", "secret", "987654", "trace_id", "2025-01-01"} {
				if bytes.Contains(raw, []byte(forbidden)) {
					t.Errorf("persisted %q", forbidden)
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		for _, h := range slot.Routes {
			data, err := json.Marshal(h.Samples)
			if err != nil || enabled && string(data) != `[{"duration_ms":0,"status":200,"business":"unknown"}]` {
				t.Fatal(string(data), err)
			}
		}
	}
}

func TestDiscoverySamplesCapacity(t *testing.T) {
	j, err := openJournal(filepath.Join(t.TempDir(), "history.db"), "test", false, false)
	if err != nil {
		t.Fatal(err)
	}
	defer j.close()
	s := discoveryStore{db: j.db, end: time.Now().UTC().Truncate(time.Minute), width: time.Minute, rca: true}
	addRoute := func(i int) {
		t.Helper()
		for _, e := range []requestEvidence{{300, 200, "success"}, {200, 500, "unknown"}, {100, 200, "failure"}} {
			if err := s.visit(outcomes.CRIRequestSample{At: s.end.Add(-s.width), ID: fmt.Sprintf("r-%016x", i), Method: "GET",
				DurationMS: e.DurationMS, Status: e.Status, BusinessKnown: e.Business != "unknown", BusinessFailed: e.Business == "failure"}); err != nil {
				t.Fatal(err)
			}
		}
	}
	for i := range maxDiscovered {
		addRoute(i)
	}
	if err := s.Commit(nil, []byte("a")); err != nil {
		t.Fatal(err)
	}
	slot := readEvidenceSlot(t, &s)
	if slot.Capacity || len(slot.Routes) != maxDiscovered {
		t.Fatal("lost routes at capacity")
	}
	for _, h := range slot.Routes {
		if len(h.Samples) != 3 {
			t.Fatal(h.Samples)
		}
	}
	addRoute(maxDiscovered)
	if err := s.Commit([]byte("a"), []byte("b")); err != nil {
		t.Fatal(err)
	}
	if slot := readEvidenceSlot(t, &s); !slot.Capacity || len(slot.Routes) != 0 {
		t.Fatal("overflow retained partial evidence")
	}
}
