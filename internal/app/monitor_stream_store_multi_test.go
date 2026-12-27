package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sky-bai/opsagent/pkg/outcomes"
	bolt "go.etcd.io/bbolt"
)

func streamStoreDB(t *testing.T) *bolt.DB {
	t.Helper()
	db, err := bolt.Open(filepath.Join(t.TempDir(), "stream.db"), 0600, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func TestStreamStoreMultiRestart(t *testing.T) {
	end := time.Date(2026, 1, 2, 3, 4, 0, 0, time.UTC)
	db := streamStoreDB(t)
	const routes = 8
	fresh := func() *streamStore { return &streamStore{db: db, windows: make([]outcomes.CRIWindow, routes)} }
	s := fresh()
	if c, err := s.Load(); err != nil || c != nil {
		t.Fatal(c, err)
	}
	for i := range s.windows {
		path := fmt.Sprintf("/route%d", i)
		row := fmt.Sprintf(`2026-01-02T03:03:01Z stdout F {"service":"orders","method":"GET","route":"%s","status":200,"duration_ms":%d}`, path, i+1)
		opts := outcomes.CRIOptions{Options: outcomes.Options{Service: "orders"}, Batch: true, Route: path, Method: "GET"}
		if err := s.windows[i].Add(context.Background(), strings.NewReader(row), opts, end, time.Minute); err != nil {
			t.Fatal(err)
		}
	}
	cursor := []byte("first")
	if err := s.Commit(nil, cursor); err != nil {
		t.Fatal(err)
	}
	stale := fresh()
	if _, err := stale.Load(); err != nil {
		t.Fatal(err)
	}
	s = fresh()
	c, err := s.Load()
	if err != nil || !bytes.Equal(c, cursor) {
		t.Fatal(c, err)
	}
	for i := range s.windows {
		stats, _ := s.windows[i].Summary(end, time.Minute, 3)
		if stats.Matched != 1 || stats.P95MS != i+1 {
			t.Fatalf("window %d: %+v", i, stats)
		}
	}

	// Same offset, different minute data. An older snapshot must not restore
	// expired counts or advance the cursor independently of the aggregate.
	s.windows[0] = outcomes.CRIWindow{}
	if err := s.Commit(cursor, cursor); err != nil {
		t.Fatal(err)
	}
	if stale.Commit(cursor, []byte("later")) == nil {
		t.Fatal("stale aggregate committed")
	}
	s = fresh()
	if got, err := s.Load(); err != nil || !bytes.Equal(got, cursor) {
		t.Fatal(got, err)
	}
	if v, _ := s.windows[0].Summary(end, time.Minute, 3); v.Matched != 0 {
		t.Fatal(v)
	}
	if v, _ := s.windows[1].Summary(end, time.Minute, 3); v.P95MS != 2 {
		t.Fatal(v)
	}
	s.windows = s.windows[:2]
	if s.Commit(cursor, cursor) == nil {
		t.Fatal("accepted changed route count")
	}
}

func TestStreamStoreSingleAndMultiFormats(t *testing.T) {
	db := streamStoreDB(t)
	newStore := func(n int) *streamStore { return &streamStore{db: db, windows: make([]outcomes.CRIWindow, n)} }
	for _, n := range []int{0, 1, 9} {
		if _, err := newStore(n).Load(); err == nil {
			t.Fatalf("accepted %d routes", n)
		}
	}
	// Seed the exact single-route object and digest produced by prior builds.
	save := func(data []byte, corrupt bool) {
		t.Helper()
		sum := sha256.Sum256(data)
		if corrupt {
			sum[0] ^= 1
		}
		if err := db.Update(func(tx *bolt.Tx) error {
			b, err := tx.CreateBucketIfNotExists([]byte(streamBucket))
			if err != nil {
				return err
			}
			if err = b.Put([]byte("cursor"), []byte("first")); err != nil {
				return err
			}
			if err = b.Put([]byte("window"), data); err != nil {
				return err
			}
			return b.Put([]byte("digest"), sum[:])
		}); err != nil {
			t.Fatal(err)
		}
	}
	save([]byte("{}"), false)
	single := &streamStore{db: db}
	c, err := single.Load()
	if err != nil || string(c) != "first" {
		t.Fatal(c, err)
	}
	if err = single.Commit(c, []byte("second")); err != nil {
		t.Fatal(err)
	}
	if err = db.View(func(tx *bolt.Tx) error {
		if string(tx.Bucket([]byte(streamBucket)).Get([]byte("window"))) != "{}" {
			return errJournal
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for _, raw := range []string{"{}", "null", "[]", "[{}]", "[{},{},{}]", "[{},null]", `[{},{"bad":0}]`, "[{},{}", "[{},{}]{}"} {
		save([]byte(raw), false)
		if _, err := newStore(2).Load(); err == nil {
			t.Fatalf("accepted %q", raw)
		}
	}
	save([]byte("[{},{}]"), true)
	if _, err := newStore(2).Load(); err == nil {
		t.Fatal("accepted damaged digest")
	}
	save([]byte("[{},{}]"), false)
	if _, err := (&streamStore{db: db}).Load(); err == nil {
		t.Fatal("single route accepted array")
	}
	if _, err := newStore(2).Load(); err != nil {
		t.Fatal(err)
	}
	large := bytes.Repeat([]byte{' '}, (8<<20)+1)
	copy(large, "[{},{}]")
	save(large, false)
	if _, err := newStore(2).Load(); err == nil {
		t.Fatal("accepted oversized aggregate")
	}
}
