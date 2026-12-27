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
	db         *bolt.DB
	window     outcomes.CRIWindow
	windows    []outcomes.CRIWindow // nil retains the original single-route JSON object
	routeCount int
	digest     []byte
	loaded     bool
	cursor     []byte
}

// Multi-route state is one ordered array. The journal scope binds its order
// to the configured routes. Never resize the destination to fit saved data.
func (s *streamStore) decode(data []byte) error {
	if s.windows == nil {
		return json.Unmarshal(data, &s.window)
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('[') || !json.Valid(data) {
		return errJournal
	}
	next := make([]outcomes.CRIWindow, len(s.windows))
	for i := range next {
		if dec.Decode(&next[i]) != nil {
			return errJournal
		}
	}
	if dec.More() {
		return errJournal
	}
	copy(s.windows, next)
	return nil
}

func (s *streamStore) routes() int {
	if s.windows == nil {
		return 1
	}
	if len(s.windows) < 2 || len(s.windows) > 8 {
		return 0
	}
	return len(s.windows)
}

func (s *streamStore) Load() ([]byte, error) {
	count := s.routes()
	if count == 0 || s.loaded && s.routeCount != count {
		return nil, errJournal
	}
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
			if !bytes.Equal(b.Get([]byte("digest")), sum[:]) || s.decode(data) != nil {
				return errJournal
			}
			s.cursor = bytes.Clone(c)
			s.digest = sum[:]
			return nil
		})
		if err != nil {
			return nil, errJournal
		}
		s.routeCount = count
		s.loaded = true
	}
	return bytes.Clone(s.cursor), nil
}

func (s *streamStore) Commit(previous, next []byte) error {
	if !s.loaded || s.routes() != s.routeCount ||
		!bytes.Equal(previous, s.cursor) || len(next) == 0 || len(next) > 16<<10 {
		return errJournal
	}
	var state any = &s.window
	if s.windows != nil {
		state = s.windows
	}
	data, err := json.Marshal(state)
	if err != nil || len(data) > 8<<20 {
		return errJournal
	}
	sum := sha256.Sum256(data)
	err = s.db.Update(func(tx *bolt.Tx) error {
		b, err := tx.CreateBucketIfNotExists([]byte(streamBucket))
		// An idle poll may expire old minute buckets without moving the cursor.
		if err != nil || !bytes.Equal(previous, b.Get([]byte("cursor"))) ||
			!bytes.Equal(s.digest, b.Get([]byte("digest"))) {
			return errJournal
		}
		if bytes.Equal(next, previous) && bytes.Equal(sum[:], s.digest) {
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
	s.digest = sum[:]
	return nil
}
