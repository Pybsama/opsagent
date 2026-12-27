//go:build linux || darwin

package logcursor

import (
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
)

type fileID = [2]uint64

func identity(info os.FileInfo) fileID {
	s := info.Sys().(*syscall.Stat_t)
	return fileID{uint64(s.Dev), uint64(s.Ino)}
}

func key(c checkpoint) fileID { return fileID{c.Device, c.Inode} }

func initial(id fileID, binding [32]byte) checkpoint {
	return checkpoint{Version: 1, Source: binding, Device: id[0], Inode: id[1], Tail: sha256.Sum256(nil)}
}

func (l *ledger) warn(reason string) {
	if l.Gap == "" {
		l.Gap = reason
	}
}

var errArchives = errors.New("归档文件不可用、编号冲突或超过上限，请核对同目录归档和检查点")

type archive struct {
	number int
	path   string
	info   os.FileInfo
}

// Accept only a basename prefix followed by a positive decimal counter.
// Discover by metadata, but only open identities needed by this reader.
func archiveNumber(name, prefix string) (int, bool) {
	suffix, ok := strings.CutPrefix(name, prefix)
	if !ok || suffix == "" || strings.Trim(suffix, "0123456789") != "" {
		return 0, false
	}
	n, err := strconv.ParseUint(suffix, 10, 31)
	return int(n), err == nil && n != 0
}

func archives(dir string, opts Options, active fileID) ([]archive, error) {
	d, err := os.Open(dir)
	if err != nil {
		return nil, errArchives
	}
	defer d.Close()
	names, err := d.Readdirnames(4097)
	if (err != nil && err != io.EOF) || len(names) > 4096 {
		return nil, errArchives
	}
	var found []archive
	seen := map[fileID]bool{active: true}
	for _, name := range names {
		n, ok := archiveNumber(name, opts.ArchivePrefix)
		if !ok {
			continue
		}
		path := filepath.Join(dir, name)
		info, err := os.Lstat(path)
		if err != nil || !info.Mode().IsRegular() || info.Sys().(*syscall.Stat_t).Nlink != 1 || seen[identity(info)] {
			return nil, errArchives
		}
		seen[identity(info)] = true
		found = append(found, archive{n, path, info})
	}
	slices.SortFunc(found, func(a, b archive) int {
		if opts.ArchiveOrder == "desc" {
			return b.number - a.number
		}
		return a.number - b.number
	})
	for i := 1; i < len(found); i++ {
		if found[i].number == found[i-1].number {
			return nil, errArchives
		}
	}
	return found, nil
}

// Extend only after the last known generation. Never import pre-existing
// archives on first use or guess history when there is no surviving anchor.
func (l *ledger) extend(active checkpoint, files []archive, session *Session, order string) error {
	if len(l.Files) != 0 {
		last := key(l.Files[len(l.Files)-1])
		if last == key(active) {
			return nil
		}
		i := slices.IndexFunc(files, func(a archive) bool { return identity(a.info) == last })
		if i < 0 {
			if session.pinned[last] == nil {
				l.warn("missing_archive")
			} else if len(files) > 0 {
				// A handle can recover the previous tail, but without a
				// numbered anchor we cannot order other visible archives.
				l.warn("archive_sequence")
			}
		} else {
			step := 1
			if order == "desc" {
				step = -1
			}
			for j := i + 1; j < len(files); j++ {
				if files[j].number-files[j-1].number != step {
					l.warn("archive_sequence")
				}
				if len(l.Files) >= maxFiles-1 {
					return errArchives
				}
				l.Files = append(l.Files, initial(identity(files[j].info), active.Source))
			}
			if order == "desc" && files[len(files)-1].number != 1 {
				l.warn("archive_sequence")
			}
		}
	}
	if len(l.Files) >= maxFiles {
		return errArchives
	}
	l.Files = append(l.Files, active)
	if !l.valid(active.Source) {
		return errArchives
	}
	return nil
}

// recoverBatch owns active. Retain descriptors only after a successful
// commit, so rename/unlink between polls cannot invalidate an open cursor.
func recoverBatch(ctx context.Context, opts Options, path string, dir, active *os.File, info os.FileInfo, emit func(Batch) error) error {
	keep := false
	defer func() {
		if !keep {
			active.Close()
		}
	}()
	if _, ok := archiveNumber(filepath.Base(path), opts.ArchivePrefix); ok {
		return errArchives
	}
	target := ledgerTarget{dir: dir, store: opts.Store}
	if opts.Store == nil {
		cp, err := filepath.Abs(opts.Checkpoint)
		if err != nil {
			return errCheckpoint
		}
		if _, ok := archiveNumber(filepath.Base(cp), opts.ArchivePrefix); ok && filepath.Dir(cp) == filepath.Dir(path) {
			return errArchives
		}
		target.path = cp
	}
	binding := sha256.Sum256([]byte("multi\x00" + path + "\x00" + opts.ArchivePrefix + "\x00" + opts.ArchiveOrder + "\x00" + opts.Scope))
	prev, err := target.load(binding, info)
	if err != nil {
		return err
	}
	id := identity(info)
	next := ledger{Files: slices.Clone(prev.Files), Gap: prev.Gap}
	var files []archive
	if len(prev.Files) > 1 || len(prev.Files) == 1 && key(prev.Files[0]) != id {
		files, err = archives(filepath.Dir(path), opts, id)
		if err != nil {
			return err
		}
	}
	if err := next.extend(initial(id, binding), files, opts.Session, opts.ArchiveOrder); err != nil {
		return err
	}
	switched := false
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		head := next.Files[0]
		f, snap := active, info
		archived := key(head) != id
		if archived {
			f = opts.Session.pinned[key(head)]
			if f != nil {
				snap, err = f.Stat()
			} else {
				i := slices.IndexFunc(files, func(a archive) bool { return identity(a.info) == key(head) })
				if i < 0 {
					next.warn("missing_archive")
					next.Files = next.Files[1:]
					switched = true
					continue
				}
				f, snap, err = openRegular(files[i].path, files[i].info)
				if err == nil {
					defer f.Close()
				}
			}
			if err != nil {
				return errArchives
			}
		}
		b, progress, err := readBatch(f, snap, head, binding, opts.MaxBytes)
		if err != nil {
			return err
		}
		if b.Gap == "truncated" {
			if archived {
				next.warn("archive_changed")
			} else {
				next.warn("truncated")
			}
		}
		// A completed archive stays at the head until a subsequent read
		// confirms EOF. An incomplete final line cannot block newer files.
		if archived && len(b.Data) == 0 {
			if b.Partial {
				next.warn("partial_archive")
			}
			next.Files = next.Files[1:]
			switched = true
			continue
		}
		if switched && b.Gap == "" {
			b.Gap = "rotated"
		}
		b.HasCheckpoint = len(prev.Files) != 0
		b.FileRole = "active"
		if archived {
			b.FileRole = "archive"
		}
		b.HistoryGap, b.PendingFiles = next.Gap, len(next.Files)-1
		next.Files[0] = progress
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := emit(b); err != nil {
			return err
		}
		err = target.commit(ctx, prev, next, func() bool {
			current, e := os.Lstat(path)
			if e != nil || !os.SameFile(info, current) || current.Size() < info.Size() {
				return false
			}
			after, e := f.Stat()
			return e == nil && after.Size() >= snap.Size() && matches(f, progress) &&
				(b.Gap == "truncated" || head.Offset == 0 || matches(f, head))
		})
		if err != nil {
			return err
		}
		opts.Session.retain(next, id, active)
		keep = true
		return nil
	}
}

func (s *Session) retain(next ledger, id fileID, active *os.File) {
	if s.pinned == nil {
		s.pinned = make(map[fileID]*os.File)
	}
	for k, f := range s.pinned {
		if k == id || !slices.ContainsFunc(next.Files, func(c checkpoint) bool { return key(c) == k }) {
			f.Close()
			delete(s.pinned, k)
		}
	}
	s.pinned[id] = active
}
