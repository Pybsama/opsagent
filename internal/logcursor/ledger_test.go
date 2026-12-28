//go:build linux || darwin

package logcursor

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func ledgerFixture(n int) ledger {
	l := ledger{Files: make([]checkpoint, n)}
	for i := range l.Files {
		l.Files[i] = checkpoint{
			Version: 1, Device: 8, Inode: uint64(i + 1),
			Source: sha256.Sum256([]byte("private-scope")), Tail: sha256.Sum256(nil),
		}
	}
	return l
}

func TestLedgerRoundTrip(t *testing.T) {
	o := fixture(t, "private-record\n")
	dir, err := os.Open(filepath.Dir(o.Checkpoint))
	check(t, err)
	defer dir.Close()
	target := ledgerTarget{path: o.Checkpoint, dir: dir}
	source, err := os.Stat(o.Path)
	check(t, err)
	first := ledgerFixture(maxFiles)
	first.Files[0].Offset = 15
	first.Files[0].Tail = sha256.Sum256([]byte("private-record\n"))
	first.Gap = "missing_archive"
	binding := first.Files[0].Source
	prev, err := target.load(binding, source)
	check(t, err)
	if !prev.equal(ledger{}) {
		t.Fatal("expected missing checkpoint")
	}
	write := func(from, to ledger) {
		t.Helper()
		check(t, target.commit(context.Background(), from, to, func() bool { return true }))
	}
	write(prev, first)
	info, err := os.Stat(o.Checkpoint)
	check(t, err)
	if info.Mode().Perm() != 0600 || bytes.Contains(contents(t, o.Checkpoint), []byte("private-")) {
		t.Fatal("unexpected permissions or plaintext")
	}
	got, err := target.load(binding, source)
	check(t, err)
	if !first.equal(got) {
		t.Fatal("checkpoint did not preserve file order, offsets or gap")
	}
	write(got, got)
	idle, err := os.Stat(o.Checkpoint)
	check(t, err)
	if !os.SameFile(info, idle) {
		t.Fatal("idle poll unnecessarily rewrote ledger")
	}
	write(got, ledger{Files: got.Files[1:], Gap: "truncated"})
	replaced, err := os.Stat(o.Checkpoint)
	check(t, err)
	got, err = target.load(binding, source)
	check(t, err)
	if os.SameFile(idle, replaced) || !got.equal(ledger{Files: first.Files[1:], Gap: first.Gap}) {
		t.Fatal("expected atomic replacement preserving the original gap")
	}
	if _, err := target.load(sha256.Sum256(nil), nil); err != errCheckpoint {
		t.Fatal("accepted other source")
	}
	if _, err := target.load(binding, replaced); err != errCheckpoint {
		t.Fatal("checkpoint aliases input")
	}
	if _, err := load(o.Checkpoint, binding, nil); err != errCheckpoint {
		t.Fatal("legacy reader accepted v2")
	}
}

func TestLedgerValidation(t *testing.T) {
	o := fixture(t, "")
	target := ledgerTarget{path: o.Checkpoint}
	l := ledgerFixture(2)
	binding := l.Files[0].Source
	good := l.encode()
	damaged := bytes.Clone(good)
	damaged[5] ^= 1
	rejectBytes := func(b []byte) {
		t.Helper()
		check(t, os.WriteFile(o.Checkpoint, b, 0600))
		if _, err := target.load(binding, nil); err != errCheckpoint {
			t.Fatal("invalid ledger accepted")
		}
	}
	for _, b := range [][]byte{nil, {2}, good[:len(good)-1], append(bytes.Clone(good), 0), damaged,
		l.Files[0].encode(), ledger{}.encode(), ledgerFixture(maxFiles + 1).encode()} {
		rejectBytes(b)
	}
	// Malformed records must fail even with a valid checksum.
	for _, corrupt := range []func(*ledger){
		func(l *ledger) { l.Files[1] = l.Files[0] },
		func(l *ledger) { l.Files[1].Inode = 0 },
		func(l *ledger) { l.Files[1].Version = 0 },
		func(l *ledger) { l.Files[1].Offset = -1 },
		func(l *ledger) { l.Files[1].Tail[0]++ },
		func(l *ledger) { l.Files[1].Source[0]++ },
		func(l *ledger) { l.Gap = "unknown" },
	} {
		bad := ledgerFixture(2)
		corrupt(&bad)
		rejectBytes(bad.encode())
	}
	check(t, os.WriteFile(o.Checkpoint, good, 0600))
	check(t, os.Chmod(o.Checkpoint, 0644))
	if _, err := target.load(binding, nil); err != errCheckpoint {
		t.Fatal("accepted public ledger")
	}
}

func TestLedgerFailedCommit(t *testing.T) {
	o := fixture(t, "")
	dir, err := os.Open(filepath.Dir(o.Checkpoint))
	check(t, err)
	defer dir.Close()
	target := ledgerTarget{path: o.Checkpoint, dir: dir}
	old, next := ledgerFixture(2), ledgerFixture(3)
	check(t, os.WriteFile(o.Checkpoint, old.encode(), 0600))
	always := func() bool { return true }
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	for _, tc := range []struct {
		ctx        context.Context
		prev, next ledger
		stable     func() bool
		want       error
	}{
		{ctx, old, next, always, context.Canceled},
		{context.Background(), old, next, func() bool { return false }, errChanged},
		{context.Background(), ledgerFixture(1), next, always, errCheckpoint},
		{context.Background(), old, ledger{}, always, errCheckpoint},
		{context.Background(), old, ledgerFixture(maxFiles + 1), always, errCheckpoint},
	} {
		err := target.commit(tc.ctx, tc.prev, tc.next, tc.stable)
		if !errors.Is(err, tc.want) || !bytes.Equal(contents(t, o.Checkpoint), old.encode()) {
			t.Fatalf("expected %v without advancing the cursor, got %v", tc.want, err)
		}
	}
	entries, err := os.ReadDir(filepath.Dir(o.Checkpoint))
	check(t, err)
	if len(entries) != 2 {
		t.Fatal("leaked temporary checkpoint")
	}
}
