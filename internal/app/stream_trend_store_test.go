package app

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	bolt "go.etcd.io/bbolt"
)

func trendStorePoint(end time.Time, ms int) streamMinutePoint {
	return streamMinutePoint{End: end, Routes: []streamMinuteRow{{RouteLabel: "default", State: "ready", Matched: 1, P50MS: ms, P95MS: ms, P99MS: ms}}}
}

func TestStreamTrendStoreMerge(t *testing.T) {
	end := time.Date(2026, 1, 8, 1, 0, 0, 0, time.UTC)
	var updates []streamMinutePoint
	for i := 0; i <= 60; i++ {
		updates = append(updates, trendStorePoint(end.Add(-time.Duration(i)*time.Minute), i))
	}
	// An out-of-order correction in another time zone wins for the same minute.
	local := end.In(time.FixedZone("UTC+8", 8*3600))
	updates = append(updates, trendStorePoint(local.Add(time.Second), 91))
	j := &journal{}
	if err := j.recordWithTrend(incident{}, updates); err != nil {
		t.Fatal(err)
	}
	before := j.snapshot().CRITrend
	updates[len(updates)-1].Routes[0].Matched = 0
	if len(before) != 60 || before[0].Routes[0].P95MS != 59 || before[59].End != end || before[59].Routes[0].Matched != 1 || before[59].Routes[0].P95MS != 91 {
		t.Fatal("incorrect retention or caller-owned snapshot")
	}
	updates = []streamMinutePoint{trendStorePoint(end, 99), trendStorePoint(end.Add(59*time.Minute), 100)}
	if err := j.recordWithTrend(incident{}, updates); err != nil {
		t.Fatal(err)
	}
	after := j.snapshot().CRITrend
	if len(after) != 2 || after[0].Routes[0].P95MS != 99 || before[59].Routes[0].P95MS != 91 {
		t.Fatal("older snapshot changed or a gap was filled")
	}
}

func TestStreamTrendStoreTransaction(t *testing.T) {
	path := filepath.Join(t.TempDir(), "trend.db")
	open := func(readOnly bool) *journal {
		t.Helper()
		j, err := openJournal(path, "scope", false, readOnly)
		if err != nil {
			t.Fatal(err)
		}
		return j
	}
	j := open(false)
	end := time.Date(2026, 1, 8, 1, 0, 0, 0, time.UTC)
	e := incident{ID: "first", At: end, Service: "orders", Changed: true}
	if err := j.record(e); err != nil {
		t.Fatal(err)
	}
	j.close()
	j = open(false)
	if len(j.snapshot().Incidents) != 1 || len(j.snapshot().CRITrend) != 0 {
		t.Fatal("legacy journal")
	}
	points := []streamMinutePoint{{End: end, Routes: []streamMinuteRow{
		{RouteLabel: "checkout", State: "ready", Matched: 3, P50MS: 50, P95MS: 90, P99MS: 90, Errors: 1},
		{RouteLabel: "pay", State: "idle"},
	}}}
	heartbeat := incident{At: end, Service: "orders"}
	if err := j.recordWithTrend(heartbeat, points); err != nil {
		t.Fatal(err)
	}
	txID := func() int {
		var n int
		if err := j.db.View(func(tx *bolt.Tx) error { n = tx.ID(); return nil }); err != nil {
			t.Fatal(err)
		}
		return n
	}
	id := txID()
	if err := j.recordWithTrend(heartbeat, points); err != nil || txID() != id {
		t.Fatal("unchanged heartbeat wrote to disk", err)
	}
	// The trend is staged before the event. An oversized event must roll back both.
	points[0].Routes[0].Errors = 2
	e.ID = strings.Repeat("x", maxSnapshotBytes)
	if j.recordWithTrend(e, points) == nil || j.snapshot().CRITrend[0].Routes[0].Errors != 1 || txID() != id {
		t.Fatal("failed transaction changed snapshot")
	}
	j.close()
	j = open(true)
	defer j.close()
	v := j.snapshot()
	if len(v.Incidents) != 1 || v.Incidents[0].ID != "first" || len(v.CRITrend) != 1 || v.CRITrend[0].Routes[0].Errors != 1 || v.CRITrend[0].Routes[1].State != "idle" {
		t.Fatal("restart lost the last committed pair")
	}
}

func TestStreamTrendStoreRejectsInvalid(t *testing.T) {
	end := time.Date(2026, 1, 8, 1, 0, 0, 0, time.UTC)
	a, b := streamMinuteRow{RouteLabel: "a", State: "empty"}, streamMinuteRow{RouteLabel: "b", State: "partial"}
	for _, rows := range [][]streamMinuteRow{
		nil, {a}, {b, a}, {a, a}, {{RouteLabel: "default", State: "ready"}},
		{{RouteLabel: "default", State: "history_gap", P95MS: 12}},
		{{RouteLabel: "default", State: "ready", Matched: 1, Errors: 2}},
		{{RouteLabel: "default", State: "ready", Matched: 1, P50MS: 55, P95MS: 50}},
		{{RouteLabel: "default", State: "bad"}}, {a, {RouteLabel: "private/path", State: "idle"}},
	} {
		if _, _, err := mergeStreamTrend(nil, []streamMinutePoint{{End: end, Routes: rows}}); err == nil {
			t.Fatalf("accepted %v", rows)
		}
	}
	db := streamStoreDB(t)
	raw := func(points ...streamMinutePoint) []byte {
		b, err := json.Marshal(points)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	p := trendStorePoint(end, 100)
	for i, data := range [][]byte{
		raw(p), raw(p, p), raw(p, trendStorePoint(end.Add(time.Hour), 150)),
		raw(trendStorePoint(end.Add(time.Second), 100)),
		bytes.Replace(raw(p), []byte(`"matched":1`), []byte(`"private":1,"matched":1`), 1),
		[]byte("null"), []byte("[]"), bytes.Repeat([]byte{' '}, trendMaxBytes+1),
	} {
		if err := db.Update(func(tx *bolt.Tx) error {
			b, err := tx.CreateBucketIfNotExists([]byte(trendBucket))
			if err != nil {
				return err
			}
			sum := sha256.Sum256(data)
			if i == 0 {
				sum[0] ^= 1
			}
			if err = b.Put([]byte("digest"), sum[:]); err != nil {
				return err
			}
			return b.Put([]byte("points"), data)
		}); err != nil {
			t.Fatal(err)
		}
		if err := db.View(func(tx *bolt.Tx) error { _, err := loadStreamTrend(tx); return err }); err != errJournal {
			t.Fatalf("accepted corrupt row %d", i)
		}
	}
}
