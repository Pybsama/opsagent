//go:build linux || darwin

package logcursor

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strconv"
	"testing"
)

func recoveryOptions(t *testing.T) Options {
	t.Helper()
	o := fixture(t, "A\nB\n")
	o.MaxBytes = 2
	o.ArchivePrefix, o.ArchiveOrder = "archive-", "asc"
	o.Session = &Session{}
	t.Cleanup(o.Session.Close)
	expect(t, o, "A\n", 0, true, false, "")
	return o
}

func TestRecoveryUnlinkedFile(t *testing.T) {
	o := recoveryOptions(t)
	check(t, os.Remove(o.Path))
	check(t, os.WriteFile(o.Path, []byte("C\n"), 0600))
	check(t, Consume(context.Background(), o, func(b Batch) error {
		if b.FileRole != "archive" || b.PendingFiles != 1 || string(b.Data) != "B\n" || b.HistoryGap != "" {
			t.Fatalf("unexpected unlinked tail: %+v", b)
		}
		return nil
	}))
	if len(o.Session.pinned) != 2 {
		t.Fatal("expected the old and current files to remain open")
	}
	expect(t, o, "C\n", 0, false, false, "rotated")
	if len(o.Session.pinned) != 1 {
		t.Fatal("retired handle still open")
	}
	o.Session.Close()
	expect(t, o, "", 2, false, false, "")
}

func TestRecoveryRejectUnsafeDiscovery(t *testing.T) {
	for _, test := range []string{"symlink", "hardlink", "ambiguous", "limit"} {
		t.Run(test, func(t *testing.T) {
			o := recoveryOptions(t)
			before := contents(t, o.Checkpoint)
			prefix := filepath.Join(filepath.Dir(o.Path), o.ArchivePrefix)
			check(t, os.Rename(o.Path, prefix+"1"))
			check(t, os.WriteFile(o.Path, []byte("C\n"), 0600))
			switch test {
			case "symlink":
				check(t, os.Symlink(o.Path, prefix+"2"))
			case "hardlink":
				check(t, os.Link(o.Path, prefix+"2"))
			case "ambiguous":
				check(t, os.WriteFile(prefix+"01", nil, 0600))
			case "limit":
				for i := 2; i <= maxFiles; i++ {
					check(t, os.WriteFile(prefix+strconv.Itoa(i), nil, 0600))
				}
			}
			reject(t, o)
			if !bytes.Equal(before, contents(t, o.Checkpoint)) {
				t.Fatal("unsafe directory advanced checkpoint")
			}
		})
	}
}
