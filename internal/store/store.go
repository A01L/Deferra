// Package store keeps jobs on disk in a single bbolt file (jobs.db).
package store

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"time"

	bolt "go.etcd.io/bbolt"

	"github.com/A01L/Deferra/internal/job"
)

var (
	bJobs = []byte("jobs")
	bKeys = []byte("keys")
	bMeta = []byte("meta")
)

// ErrNotFound is returned when a job does not exist.
var ErrNotFound = errors.New("job not found")

// Store wraps the bbolt database.
type Store struct{ db *bolt.DB }

// FileName is the database file inside the data dir.
const FileName = "jobs.db"

// Open opens (or creates) dataDir/jobs.db.
func Open(dataDir string) (*Store, error) {
	if err := os.MkdirAll(dataDir, 0o750); err != nil {
		return nil, err
	}
	db, err := bolt.Open(filepath.Join(dataDir, FileName), 0o640, &bolt.Options{Timeout: 3 * time.Second})
	if err != nil {
		if errors.Is(err, bolt.ErrTimeout) {
			return nil, errors.New("jobs.db is locked: is another deferra serve running?")
		}
		return nil, err
	}
	err = db.Update(func(tx *bolt.Tx) error {
		for _, b := range [][]byte{bJobs, bKeys, bMeta} {
			if _, err := tx.CreateBucketIfNotExists(b); err != nil {
				return err
			}
		}
		m := tx.Bucket(bMeta)
		if m.Get([]byte("schema")) == nil {
			return m.Put([]byte("schema"), []byte("1"))
		}
		return nil
	})
	if err != nil {
		db.Close()
		return nil, err
	}
	return &Store{db: db}, nil
}

// Close closes the database.
func (s *Store) Close() error { return s.db.Close() }

func put(tx *bolt.Tx, j *job.Job) error {
	b, err := json.Marshal(j)
	if err != nil {
		return err
	}
	return tx.Bucket(bJobs).Put([]byte(j.ID), b)
}

func get(tx *bolt.Tx, id string) (*job.Job, error) {
	v := tx.Bucket(bJobs).Get([]byte(id))
	if v == nil {
		return nil, ErrNotFound
	}
	var j job.Job
	if err := json.Unmarshal(v, &j); err != nil {
		return nil, err
	}
	return &j, nil
}

// Create stores a new job. If j.Key is set and already used, the existing job is
// returned with dup=true and nothing is written.
func (s *Store) Create(j *job.Job) (out *job.Job, dup bool, err error) {
	err = s.db.Update(func(tx *bolt.Tx) error {
		if j.Key != "" {
			if id := tx.Bucket(bKeys).Get([]byte(j.Key)); id != nil {
				if ex, e := get(tx, string(id)); e == nil {
					out, dup = ex, true
					return nil
				}
			}
			if err := tx.Bucket(bKeys).Put([]byte(j.Key), []byte(j.ID)); err != nil {
				return err
			}
		}
		out = j
		return put(tx, j)
	})
	return out, dup, err
}

// Get returns one job.
func (s *Store) Get(id string) (*job.Job, error) {
	var j *job.Job
	err := s.db.View(func(tx *bolt.Tx) error {
		var e error
		j, e = get(tx, id)
		return e
	})
	return j, err
}

// Update loads a job, lets fn change it and saves it atomically.
// If fn returns an error nothing is saved. Version and UpdatedAt are bumped.
func (s *Store) Update(id string, fn func(j *job.Job) error) (*job.Job, error) {
	var out *job.Job
	err := s.db.Update(func(tx *bolt.Tx) error {
		j, err := get(tx, id)
		if err != nil {
			return err
		}
		oldKey := j.Key
		if err := fn(j); err != nil {
			return err
		}
		j.Version++
		j.UpdatedAt = time.Now().UTC()
		if j.Key != oldKey {
			kb := tx.Bucket(bKeys)
			if oldKey != "" {
				_ = kb.Delete([]byte(oldKey))
			}
			if j.Key != "" {
				if ex := kb.Get([]byte(j.Key)); ex != nil && string(ex) != j.ID {
					return &job.ValidationError{Msg: "key is already used by another job"}
				}
				if err := kb.Put([]byte(j.Key), []byte(j.ID)); err != nil {
					return err
				}
			}
		}
		out = j
		return put(tx, j)
	})
	return out, err
}

// Filter selects jobs for List.
type Filter struct {
	Status string // "" = any; "pending" = scheduled+retrying
	Tag    string
	Limit  int
	Offset int
	Oldest bool // oldest first (default newest first)
}

func (f Filter) match(j *job.Job) bool {
	switch f.Status {
	case "":
	case "pending":
		if !job.Pending(j.Status) {
			return false
		}
	default:
		if j.Status != f.Status {
			return false
		}
	}
	if f.Tag != "" {
		found := false
		for _, t := range j.Tags {
			if t == f.Tag {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

// List returns jobs matching f and the total number of matches.
func (s *Store) List(f Filter) ([]*job.Job, int, error) {
	if f.Limit <= 0 {
		f.Limit = 50
	}
	var out []*job.Job
	total := 0
	err := s.db.View(func(tx *bolt.Tx) error {
		c := tx.Bucket(bJobs).Cursor()
		var k, v []byte
		next := c.Prev
		if f.Oldest {
			k, v = c.First()
			next = c.Next
		} else {
			k, v = c.Last()
		}
		for ; k != nil; k, v = next() {
			var j job.Job
			if err := json.Unmarshal(v, &j); err != nil {
				continue
			}
			if !f.match(&j) {
				continue
			}
			total++
			if total > f.Offset && len(out) < f.Limit {
				jj := j
				out = append(out, &jj)
			}
		}
		return nil
	})
	return out, total, err
}

// Each calls fn for every job (read-only).
func (s *Store) Each(fn func(j *job.Job)) error {
	return s.db.View(func(tx *bolt.Tx) error {
		return tx.Bucket(bJobs).ForEach(func(_, v []byte) error {
			var j job.Job
			if json.Unmarshal(v, &j) == nil {
				fn(&j)
			}
			return nil
		})
	})
}

// Counts returns the number of jobs per status.
func (s *Store) Counts() (map[string]int, error) {
	m := map[string]int{}
	for _, st := range job.AllStatuses {
		m[st] = 0
	}
	err := s.Each(func(j *job.Job) { m[j.Status]++ })
	return m, err
}

// Purge deletes finished jobs that finished before cutoff. Returns how many were removed.
func (s *Store) Purge(cutoff time.Time) (int, error) {
	n := 0
	err := s.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket(bJobs)
		kb := tx.Bucket(bKeys)
		var del [][]byte
		type kv struct{ key, id []byte }
		var keys []kv
		err := b.ForEach(func(k, v []byte) error {
			var j job.Job
			if json.Unmarshal(v, &j) != nil {
				return nil
			}
			if job.Final(j.Status) && j.FinishedAt != nil && j.FinishedAt.Before(cutoff) {
				del = append(del, append([]byte(nil), k...))
				if j.Key != "" {
					keys = append(keys, kv{[]byte(j.Key), []byte(j.ID)})
				}
			}
			return nil
		})
		if err != nil {
			return err
		}
		for _, k := range del {
			if err := b.Delete(k); err != nil {
				return err
			}
			n++
		}
		for _, k := range keys {
			if string(kb.Get(k.key)) == string(k.id) {
				_ = kb.Delete(k.key)
			}
		}
		return nil
	})
	return n, err
}

// Path returns the database file path.
func (s *Store) Path() string { return s.db.Path() }
