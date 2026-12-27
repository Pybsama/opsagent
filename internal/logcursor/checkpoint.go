//go:build linux || darwin

package logcursor

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"io"
	"os"
	"path/filepath"
	"syscall"
)

// Fixed-width fields keep reads bounded and exclude raw paths and log contents.
// Version zero is reserved for a missing checkpoint.
type checkpoint struct {
	Version       uint8
	Device, Inode uint64
	Offset        int64
	Source, Tail  [sha256.Size]byte
}

func (c checkpoint) encode() []byte {
	var b bytes.Buffer
	_ = binary.Write(&b, binary.BigEndian, c)
	sum := sha256.Sum256(b.Bytes())
	return append(b.Bytes(), sum[:]...)
}

// readState returns nil only for a missing checkpoint. Both formats share
// the same ownership, size and regular-file checks before decoding.
func readState(path string, source os.FileInfo, limit int) ([]byte, error) {
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil || (source != nil && os.SameFile(info, source)) {
		return nil, errCheckpoint
	}
	f, info, err := openRegular(path, info)
	if err != nil {
		return nil, errCheckpoint
	}
	defer f.Close()
	stat := info.Sys().(*syscall.Stat_t)
	if info.Mode().Perm() != 0600 || stat.Uid != uint32(os.Geteuid()) || stat.Nlink != 1 ||
		info.Size() <= 0 || info.Size() > int64(limit) {
		return nil, errCheckpoint
	}
	b, err := io.ReadAll(io.LimitReader(f, info.Size()+1))
	if err != nil || int64(len(b)) != info.Size() {
		return nil, errCheckpoint
	}
	return b, nil
}

func load(path string, binding [32]byte, source os.FileInfo) (checkpoint, error) {
	var c checkpoint
	size := binary.Size(c) + sha256.Size
	b, err := readState(path, source, size)
	if err != nil || b == nil {
		return c, err
	}
	if len(b) != size || binary.Read(bytes.NewReader(b), binary.BigEndian, &c) != nil ||
		c.Version != 1 || c.Offset < 0 || c.Source != binding || !bytes.Equal(b, c.encode()) {
		return checkpoint{}, errCheckpoint
	}
	return c, nil
}

func commit(ctx context.Context, dir *os.File, path string, prev, next checkpoint, stable func() bool) error {
	var data []byte
	if prev != next {
		data = next.encode()
	}
	return commitState(ctx, dir, path, data, func() bool {
		saved, err := load(path, next.Source, nil)
		return err == nil && saved == prev
	}, stable)
}

func commitState(ctx context.Context, dir *os.File, path string, data []byte, unchanged, stable func() bool) error {
	// An idle poll must still validate its inputs but need not sync a new file.
	var temp string
	if data != nil {
		tmp, err := os.CreateTemp(filepath.Dir(path), ".logcursor-*")
		if err != nil {
			return errCheckpoint
		}
		temp = tmp.Name()
		defer os.Remove(temp)
		if err = tmp.Chmod(0600); err == nil {
			_, err = tmp.Write(data)
		}
		if err == nil {
			err = tmp.Sync()
		}
		if closeErr := tmp.Close(); err != nil || closeErr != nil {
			return errCheckpoint
		}
	}

	// Recheck the directory and saved state even if another writer ignored flock.
	locked, err := dir.Stat()
	if err != nil {
		return errCheckpoint
	}
	current, err := os.Stat(filepath.Dir(path))
	if err != nil || !os.SameFile(locked, current) {
		return errCheckpoint
	}
	if !unchanged() {
		return errCheckpoint
	}
	if !stable() {
		return errChanged
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if temp != "" && os.Rename(temp, path) != nil {
		return errCheckpoint
	}
	return nil
}
