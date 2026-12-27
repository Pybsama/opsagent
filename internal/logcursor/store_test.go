//go:build linux || darwin

package logcursor

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

type testLedgerStore struct {
	saved              []byte
	loadErr, commitErr error
	commits            int
}

func (s *testLedgerStore) Load() ([]byte, error) { return bytes.Clone(s.saved), s.loadErr }

func (s *testLedgerStore) Commit(previous, next []byte) error {
	s.commits++
	if len(next) == 0 || (s.saved == nil) != (previous == nil) || !bytes.Equal(s.saved, previous) {
		return errors.New("invalid ledger or conflicting save")
	}
	if s.commitErr != nil {
		return s.commitErr
	}
	s.saved = bytes.Clone(next)
	return nil
}

func storeOptions(t *testing.T) (Options, *testLedgerStore) {
	t.Helper()
	o := fixture(t, "A\nB\n")
	s := &testLedgerStore{}
	o.Store, o.Checkpoint, o.MaxBytes = s, "", 2
	o.ArchivePrefix, o.ArchiveOrder = "archive-", "asc"
	o.Session = &Session{}
	t.Cleanup(o.Session.Close)
	return o, s
}

func TestLedgerStoreRotationAndIdleCommit(t *testing.T) {
	o, s := storeOptions(t)
	expect(t, o, "A\n", 0, true, false, "")
	o.Session.Close()
	check(t, os.Rename(o.Path, filepath.Join(filepath.Dir(o.Path), "archive-1")))
	check(t, os.WriteFile(o.Path, []byte("C\n"), 0600))
	check(t, Consume(context.Background(), o, func(b Batch) error {
		if !b.HasCheckpoint || string(b.Data) != "B\n" || b.FileRole != "archive" || b.PendingFiles != 1 || b.HistoryGap != "" {
			t.Fatalf("unexpected previous tail %+v", b)
		}
		return nil
	}))
	o.Session.Close()
	expect(t, o, "C\n", 0, false, false, "rotated")
	before := bytes.Clone(s.saved)
	expect(t, o, "", 2, false, false, "")
	if s.commits != 4 || !bytes.Equal(s.saved, before) {
		t.Fatal("an idle poll must commit unchanged ledger bytes with the aggregate")
	}
	// A fully retired archive has no handle left. If the active file
	// disappears between restarts the new ledger must retain that gap.
	o.Session.Close()
	check(t, os.Rename(o.Path, filepath.Join(filepath.Dir(o.Path), "unlisted")))
	check(t, os.WriteFile(o.Path, []byte("D\n"), 0600))
	for i := 0; i < 2; i++ {
		check(t, Consume(context.Background(), o, func(b Batch) error {
			if b.HistoryGap != "missing_archive" || (i == 0 && string(b.Data) != "D\n") || (i == 1 && len(b.Data) != 0) {
				t.Fatalf("historical gap lost %+v", b)
			}
			return nil
		}))
		o.Session.Close()
	}
}

func TestLedgerStoreRetryAndRevalidation(t *testing.T) {
	for _, mode := range []string{"emit", "commit", "cancel", "changed"} {
		t.Run(mode, func(t *testing.T) {
			o, s := storeOptions(t)
			expect(t, o, "A\n", 0, true, false, "")
			before := bytes.Clone(s.saved)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			failure := errors.New("rejected")
			want := failure
			calls := 1
			err := Consume(ctx, o, func(b Batch) error {
				if string(b.Data) != "B\n" {
					t.Fatalf("unexpected data: %q", b.Data)
				}
				switch mode {
				case "emit":
					return failure
				case "commit":
					calls++
					s.commitErr = failure
				case "cancel":
					want = context.Canceled
					cancel()
				case "changed":
					want = errChanged
					check(t, os.WriteFile(o.Path, []byte("A\nX\n"), 0600))
				}
				return nil
			})
			if !errors.Is(err, want) || calls != s.commits || !bytes.Equal(before, s.saved) {
				t.Fatalf("failed read advanced state: err=%v commits=%d", err, s.commits)
			}
			s.commitErr = nil
			if mode == "changed" {
				check(t, os.WriteFile(o.Path, []byte("A\nB\n"), 0600))
			}
			o.Session.Close()
			expect(t, o, "B\n", 2, false, false, "")
		})
	}
}

func TestLedgerStoreInvalidInputs(t *testing.T) {
	o, s := storeOptions(t)
	plain := o
	plain.ArchivePrefix, plain.ArchiveOrder = "", ""
	reject(t, plain)
	both := o
	both.Checkpoint = filepath.Join(filepath.Dir(o.Path), "checkpoint")
	reject(t, both)
	s.loadErr = errors.New("load failed")
	if err := reject(t, o); !errors.Is(err, s.loadErr) {
		t.Fatal(err)
	}
	s.loadErr = nil
	s.saved = []byte{}
	reject(t, o)
	s.saved = nil
	expect(t, o, "A\n", 0, true, false, "")
	other := o
	other.Scope = "another"
	reject(t, other)
	s.saved[5] ^= 1
	reject(t, o)
	if s.commits != 1 {
		t.Fatal("unexpected commit")
	}
}
