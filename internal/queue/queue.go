// Package queue is a persistent mail queue stored in a single bbolt file.
package queue

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/rs/xid"
	bolt "go.etcd.io/bbolt"
)

var (
	ErrNotFound = errors.New("message not found")
	ErrBusy     = errors.New("message is being delivered, try again later")
)

// An envelope and its body live in separate buckets so that listing the queue
// does not read bodies. The schedule bucket is an index whose keys start with
// the next attempt time: its first entry is the next message to deliver. Failed
// messages have no schedule entry.
var (
	envelopes = []byte("envelopes")
	bodies    = []byte("bodies")
	schedule  = []byte("schedule")
)

// Recipient is an address the message still has to reach, or failed to reach.
// Recipients are removed once the upstream server has accepted them.
type Recipient struct {
	Addr   string `json:"addr"`
	Failed bool   `json:"failed,omitempty"`
	Error  string `json:"error,omitempty"`
}

type Envelope struct {
	ID          string      `json:"id"`
	From        string      `json:"from"`
	Recipients  []Recipient `json:"recipients"`
	Client      string      `json:"client,omitempty"`
	Size        int         `json:"size"`
	Bounce      bool        `json:"bounce,omitempty"`
	Created     time.Time   `json:"created"`
	Expires     time.Time   `json:"expires"`
	NextAttempt time.Time   `json:"next_attempt"`
	FailedAt    time.Time   `json:"failed_at,omitzero"`
	Attempts    int         `json:"attempts"`
}

// Pending returns the recipients that still have to be tried.
func (e *Envelope) Pending() []string {
	var out []string
	for _, r := range e.Recipients {
		if !r.Failed {
			out = append(out, r.Addr)
		}
	}
	return out
}

// Message is an envelope with its content.
type Message struct {
	Envelope
	Body []byte
}

// NewID returns a unique identifier that sorts by creation time.
func NewID() string { return xid.New().String() }

type Queue struct {
	db     *bolt.DB
	maxAge time.Duration
	wake   chan struct{}

	mu       sync.Mutex
	inFlight map[string]bool
}

// Open opens or creates the queue. Messages expire maxAge after being queued.
func Open(path string, maxAge time.Duration) (*Queue, error) {
	db, err := bolt.Open(path, 0o600, &bolt.Options{Timeout: time.Second})
	if err != nil {
		if errors.Is(err, bolt.ErrTimeout) {
			err = errors.New("file is locked by another smtp-relay process")
		}
		return nil, fmt.Errorf("open queue %s: %w", path, err)
	}
	err = db.Update(func(tx *bolt.Tx) error {
		for _, name := range [][]byte{envelopes, bodies, schedule} {
			if _, err := tx.CreateBucketIfNotExists(name); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		db.Close()
		return nil, fmt.Errorf("initialize queue %s: %w", path, err)
	}
	return &Queue{db: db, maxAge: maxAge, wake: make(chan struct{}, 1), inFlight: map[string]bool{}}, nil
}

func (q *Queue) Close() error { return q.db.Close() }

// Wake receives a value when a message may have become due.
func (q *Queue) Wake() <-chan struct{} { return q.wake }

func (q *Queue) notify() {
	select {
	case q.wake <- struct{}{}:
	default:
	}
}

// New prepares a message for immediate delivery. It is not stored yet.
func (q *Queue) New(id, from string, to []string, body []byte) *Message {
	now := time.Now()
	m := &Message{Body: body, Envelope: Envelope{
		ID: id, From: from, Size: len(body),
		Created: now, Expires: now.Add(q.maxAge), NextAttempt: now,
	}}
	for _, addr := range to {
		m.Recipients = append(m.Recipients, Recipient{Addr: addr})
	}
	return m
}

// Put stores a message. When it returns nil the message is safely on disk.
func (q *Queue) Put(m *Message) error {
	if err := q.db.Update(func(tx *bolt.Tx) error { return insert(tx, m) }); err != nil {
		return err
	}
	q.notify()
	return nil
}

// Claim returns the next due message and reserves it for the caller, who must
// then call Save or Release. When nothing is due it returns nil and the time to
// wait before the next message, or 0 if there is none.
func (q *Queue) Claim(now time.Time) (*Message, time.Duration, error) {
	q.mu.Lock()
	defer q.mu.Unlock()

	var msg *Message
	var wait time.Duration
	err := q.db.View(func(tx *bolt.Tx) error {
		c := tx.Bucket(schedule).Cursor()
		for k, _ := c.First(); k != nil; k, _ = c.Next() {
			due, id := parseKey(k)
			if q.inFlight[id] {
				continue
			}
			if due.After(now) {
				wait = due.Sub(now)
				return nil
			}
			e, err := load(tx, id)
			if err != nil {
				return err
			}
			// bbolt memory is only valid during the transaction.
			body := append([]byte(nil), tx.Bucket(bodies).Get([]byte(id))...)
			msg = &Message{Envelope: *e, Body: body}
			return nil
		}
		return nil
	})
	if err != nil || msg == nil {
		return nil, wait, err
	}
	q.inFlight[msg.ID] = true
	q.notify() // let another worker look for more due messages
	return msg, 0, nil
}

// Save records the result of a delivery attempt and ends the reservation. The
// message is deleted if no recipient is left, rescheduled at NextAttempt if some
// are pending, and otherwise kept as failed. extra, if not nil, is queued in the
// same transaction. On error the message stays reserved, so that a message that
// was delivered but could not be removed is not sent again: retry Save.
func (q *Queue) Save(e *Envelope, extra *Message) error {
	err := q.db.Update(func(tx *bolt.Tx) error {
		if extra != nil {
			if err := insert(tx, extra); err != nil {
				return err
			}
		}
		if len(e.Recipients) == 0 {
			return remove(tx, e.ID)
		}
		return store(tx, e)
	})
	if err != nil {
		return err
	}
	q.Release(e.ID)
	return nil
}

// Release ends a reservation without changing the message.
func (q *Queue) Release(id string) {
	q.mu.Lock()
	delete(q.inFlight, id)
	q.mu.Unlock()
	q.notify()
}

// List returns all envelopes, oldest first.
func (q *Queue) List() ([]Envelope, error) {
	list := []Envelope{}
	err := q.db.View(func(tx *bolt.Tx) error {
		return tx.Bucket(envelopes).ForEach(func(_, v []byte) error {
			var e Envelope
			if err := json.Unmarshal(v, &e); err != nil {
				return err
			}
			list = append(list, e)
			return nil
		})
	})
	return list, err
}

// Retry makes a message due now, including its failed recipients, and restarts
// its retry period.
func (q *Queue) Retry(id string) error {
	err := q.edit(id, func(tx *bolt.Tx) error {
		e, err := load(tx, id)
		if err != nil {
			return err
		}
		for i := range e.Recipients {
			e.Recipients[i].Failed = false
		}
		now := time.Now()
		e.Attempts, e.NextAttempt, e.Expires, e.FailedAt = 0, now, now.Add(q.maxAge), time.Time{}
		return store(tx, e)
	})
	if err == nil {
		q.notify()
	}
	return err
}

// Delete drops a message without delivering it.
func (q *Queue) Delete(id string) error {
	return q.edit(id, func(tx *bolt.Tx) error { return remove(tx, id) })
}

// edit changes a message, making sure that no worker holds it.
func (q *Queue) edit(id string, fn func(*bolt.Tx) error) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.inFlight[id] {
		return ErrBusy
	}
	return q.db.Update(fn)
}

// Purge deletes messages that failed before the given time.
func (q *Queue) Purge(before time.Time) (int, error) {
	list, err := q.List()
	if err != nil {
		return 0, err
	}
	n := 0
	for _, e := range list {
		if e.FailedAt.IsZero() || !e.FailedAt.Before(before) {
			continue
		}
		if err := q.Delete(e.ID); err != nil {
			return n, err
		}
		n++
	}
	return n, nil
}

func insert(tx *bolt.Tx, m *Message) error {
	if err := tx.Bucket(bodies).Put([]byte(m.ID), m.Body); err != nil {
		return err
	}
	return write(tx, &m.Envelope)
}

func load(tx *bolt.Tx, id string) (*Envelope, error) {
	raw := tx.Bucket(envelopes).Get([]byte(id))
	if raw == nil {
		return nil, ErrNotFound
	}
	e := new(Envelope)
	if err := json.Unmarshal(raw, e); err != nil {
		return nil, fmt.Errorf("envelope %s: %w", id, err)
	}
	return e, nil
}

// store replaces the envelope of an existing message and its schedule entry.
func store(tx *bolt.Tx, e *Envelope) error {
	if err := unschedule(tx, e.ID); err != nil {
		return err
	}
	return write(tx, e)
}

func write(tx *bolt.Tx, e *Envelope) error {
	raw, err := json.Marshal(e)
	if err != nil {
		return err
	}
	if err := tx.Bucket(envelopes).Put([]byte(e.ID), raw); err != nil {
		return err
	}
	if len(e.Pending()) == 0 {
		return nil
	}
	return tx.Bucket(schedule).Put(key(e), nil)
}

func remove(tx *bolt.Tx, id string) error {
	if err := unschedule(tx, id); err != nil {
		return err
	}
	if err := tx.Bucket(bodies).Delete([]byte(id)); err != nil {
		return err
	}
	return tx.Bucket(envelopes).Delete([]byte(id))
}

func unschedule(tx *bolt.Tx, id string) error {
	e, err := load(tx, id)
	if err != nil {
		return err
	}
	return tx.Bucket(schedule).Delete(key(e))
}

func key(e *Envelope) []byte {
	return append(binary.BigEndian.AppendUint64(nil, uint64(e.NextAttempt.UnixNano())), e.ID...)
}

func parseKey(k []byte) (time.Time, string) {
	return time.Unix(0, int64(binary.BigEndian.Uint64(k))), string(k[8:])
}
