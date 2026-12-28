//go:build linux || darwin

package logcursor

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"os"
	"slices"
)

const (
	maxFiles      = 64
	ledgerVersion = 2
	ledgerHeader  = 3 // version, file count, gap code
)

// The order of these codes is part of the on-disk format.
var gapCodes = [...]string{"", "missing_archive", "truncated", "partial_archive", "archive_sequence", "archive_changed"}

// Files are ordered by consumption, with no paths or raw data stored.
// An empty ledger exists only in memory before the initial commit.
type ledger struct {
	Files []checkpoint
	Gap   string
}

func (l ledger) valid(binding [32]byte) bool {
	if len(l.Files) == 0 || len(l.Files) > maxFiles || !slices.Contains(gapCodes[:], l.Gap) {
		return false
	}
	seen := make(map[[2]uint64]bool, len(l.Files))
	for _, c := range l.Files {
		key := [2]uint64{c.Device, c.Inode}
		if c.Version != 1 || c.Source != binding || c.Offset < 0 || c.Inode == 0 || seen[key] ||
			(c.Offset == 0 && c.Tail != sha256.Sum256(nil)) {
			return false
		}
		seen[key] = true
	}
	return true
}

func (l ledger) equal(other ledger) bool {
	return l.Gap == other.Gap && slices.Equal(l.Files, other.Files)
}

func (l ledger) encode() []byte {
	var b bytes.Buffer
	b.WriteByte(ledgerVersion)
	b.WriteByte(byte(len(l.Files)))
	b.WriteByte(byte(slices.Index(gapCodes[:], l.Gap)))
	_ = binary.Write(&b, binary.BigEndian, l.Files)
	sum := sha256.Sum256(b.Bytes())
	return append(b.Bytes(), sum[:]...)
}

// The file backend holds the checkpoint directory lock. An external store
// instead serializes access and compares the previous ledger on commit.
type ledgerTarget struct {
	path  string
	dir   *os.File
	store LedgerStore
}

func (t ledgerTarget) load(binding [32]byte, source os.FileInfo) (ledger, error) {
	size := binary.Size(checkpoint{})
	var b []byte
	var err error
	if t.store != nil {
		b, err = t.store.Load()
	} else {
		b, err = readState(t.path, source, ledgerHeader+maxFiles*size+sha256.Size)
	}
	if err != nil || b == nil {
		return ledger{}, err
	}
	if len(b) < ledgerHeader+sha256.Size || b[0] != ledgerVersion || b[1] == 0 || b[1] > maxFiles ||
		int(b[2]) >= len(gapCodes) || len(b) != ledgerHeader+int(b[1])*size+sha256.Size {
		return ledger{}, errCheckpoint
	}
	body := b[:len(b)-sha256.Size]
	sum := sha256.Sum256(body)
	if !bytes.Equal(sum[:], b[len(body):]) {
		return ledger{}, errCheckpoint
	}
	l := ledger{Files: make([]checkpoint, int(b[1])), Gap: gapCodes[b[2]]}
	if binary.Read(bytes.NewReader(body[ledgerHeader:]), binary.BigEndian, l.Files) != nil || !l.valid(binding) {
		return ledger{}, errCheckpoint
	}
	return l, nil
}

func (t ledgerTarget) commit(ctx context.Context, prev, next ledger, stable func() bool) error {
	if len(next.Files) == 0 {
		return errCheckpoint
	}
	binding := next.Files[0].Source
	if !next.valid(binding) {
		return errCheckpoint
	}
	// A later success or different gap cannot clear the first recorded loss.
	if prev.Gap != "" {
		next.Gap = prev.Gap
	}
	if t.store != nil {
		if !stable() {
			return errChanged
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		var previous []byte
		if len(prev.Files) != 0 {
			previous = prev.encode()
		}
		return t.store.Commit(previous, next.encode())
	}
	var data []byte
	if !next.equal(prev) {
		data = next.encode()
	}
	return commitState(ctx, t.dir, t.path, data, func() bool {
		saved, err := t.load(binding, nil)
		return err == nil && prev.equal(saved)
	}, stable)
}
