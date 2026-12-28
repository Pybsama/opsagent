// Package logcursor consumes one bounded batch from an append-only local log.
package logcursor

import (
	"context"
	"errors"
	"os"
	"regexp"
)

// LedgerStore lets an exclusive consumer persist a multi-file cursor with
// its own aggregate state. Load returns nil for a missing ledger. Commit must
// atomically compare the saved value with previous and persist next with the
// staged aggregate, even on idle polls where the two ledgers are identical.
// A failed commit must leave both unchanged. Store errors must be path-free.
type LedgerStore interface {
	Load() ([]byte, error)
	Commit(previous, next []byte) error
}

// Options binds a checkpoint to the absolute log path and caller-defined Scope.
// MaxBytes is 1 byte through 8 MiB, including line feeds. The existing checkpoint directory
// must be readable and writable. Use a trusted directory. A nonblocking flock
// on that directory admits one consumer at a time, without a separate lock file.
// Binary checkpoints must be regular files owned by the caller with mode 0600.
type Options struct {
	Path, Checkpoint, Scope     string
	MaxBytes                    int
	ArchivePrefix, ArchiveOrder string
	Session                     *Session
	// With ArchivePrefix, Store may replace Checkpoint and its directory lock.
	Store LedgerStore
}

// Batch covers [Start, End) in the current file. Data may be empty.
// SnapshotBytes is the size observed on the opened file before this read.
// HasCheckpoint reports whether a prior checkpoint was loaded, even at zero.
// More means bytes remain past the budget. Partial means the observed EOF
// ended in an unfinished line. Neither advances End past a complete line.
// Gap is "rotated" or "truncated" when restarting at zero may have lost data.
type Batch struct {
	Data                 []byte
	Start, End           int64
	SnapshotBytes        int64
	HasCheckpoint        bool
	More, Partial        bool
	Gap                  string
	FileRole, HistoryGap string
	PendingFiles         int
}

// Session pins unlinked files until the last unread batch is committed.
// Use one session per reader. The zero value is ready to use.
type Session struct {
	pinned map[[2]uint64]*os.File
}

func (s *Session) Close() {
	for id, f := range s.pinned {
		f.Close()
		delete(s.pinned, id)
	}
}

var archivePrefix = regexp.MustCompile(`^[a-zA-Z0-9_][a-zA-Z0-9_.-]{0,126}$`)

// ValidArchivePrefix checks the basename prefix for numbered archives.
func ValidArchivePrefix(prefix string) bool { return archivePrefix.MatchString(prefix) }

// Consume calls emit once even for an empty batch. The checkpoint advances only
// after emit succeeds. A failure after emission may cause replay on retry.
// Errors from emit propagate unchanged. Use path-free errors in callbacks.
func Consume(ctx context.Context, opts Options, emit func(Batch) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if opts.Store != nil && (opts.Checkpoint != "" || opts.ArchivePrefix == "") {
		return errors.New("独立存储需要归档前缀且不能同时指定检查点文件")
	}
	if opts.Path == "" || (opts.Store == nil && opts.Checkpoint == "") || opts.MaxBytes <= 0 || opts.MaxBytes > 8<<20 || emit == nil {
		return errors.New("请指定日志、检查点和有效的单批字节上限（1 字节至 8 MiB）")
	}
	if opts.ArchivePrefix != "" {
		if !ValidArchivePrefix(opts.ArchivePrefix) || opts.Session == nil ||
			(opts.ArchiveOrder != "asc" && opts.ArchiveOrder != "desc") {
			return errors.New("请检查归档前缀和编号顺序，详见 tail -h")
		}
	} else if opts.ArchiveOrder != "" {
		return errors.New("--archive-order 需要 --archive-prefix")
	}
	return consume(ctx, opts, emit)
}
