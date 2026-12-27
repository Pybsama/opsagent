package app

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"

	"github.com/sky-bai/opsagent/pkg/outcomes"
	bolt "go.etcd.io/bbolt"
)

// One owner per journal. Save the exact same batch boundary as the minute
// counts. A failed append, validation or transaction discards this round's
// working copy. The next round reloads the last committed pair.
const streamBucket = "opsagent.cri.v1"

type streamStore struct {
	db     *bolt.DB
	window outcomes.CRIWindow
	loaded bool
	cursor []byte
}

func (s *streamStore) Load() ([]byte, error) {
	if !s.loaded {
		err := s.db.View(func(tx *bolt.Tx) error {
			b := tx.Bucket([]byte(streamBucket))
			if b == nil {
				return nil
			}
			c, data := b.Get([]byte("cursor")), b.Get([]byte("window"))
			if len(c) == 0 || len(c) > 16<<10 || len(data) == 0 || len(data) > 8<<20 {
				return errJournal
			}
			sum := sha256.Sum256(data)
			if !bytes.Equal(b.Get([]byte("digest")), sum[:]) || json.Unmarshal(data, &s.window) != nil {
				return errJournal
			}
			s.cursor = bytes.Clone(c)
			return nil
		})
		if err != nil {
			return nil, errJournal
		}
		s.loaded = true
	}
	return bytes.Clone(s.cursor), nil
}

func (s *streamStore) Commit(previous, next []byte) error {
	if !s.loaded || !bytes.Equal(previous, s.cursor) || len(next) == 0 || len(next) > 16<<10 {
		return errJournal
	}
	data, err := json.Marshal(&s.window)
	if err != nil || len(data) > 8<<20 {
		return errJournal
	}
	sum := sha256.Sum256(data)
	err = s.db.Update(func(tx *bolt.Tx) error {
		b, err := tx.CreateBucketIfNotExists([]byte(streamBucket))
		if err != nil || !bytes.Equal(previous, b.Get([]byte("cursor"))) {
			return errJournal
		}
		if bytes.Equal(next, previous) && bytes.Equal(sum[:], b.Get([]byte("digest"))) {
			return nil
		}
		if b.Put([]byte("cursor"), next) != nil || b.Put([]byte("window"), data) != nil {
			return errJournal
		}
		return b.Put([]byte("digest"), sum[:])
	})
	if err != nil {
		return errJournal
	}
	s.cursor = bytes.Clone(next)
	return nil
}
