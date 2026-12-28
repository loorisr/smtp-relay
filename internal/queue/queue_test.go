package queue

import (
	"errors"
	"path/filepath"
	"testing"
	"time"
)

func open(t *testing.T, path string) *Queue {
	t.Helper()
	q, err := Open(path, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { q.Close() })
	return q
}

func put(t *testing.T, q *Queue, due time.Time, to ...string) string {
	t.Helper()
	m := q.New(NewID(), "from@x.fr", to, []byte("body of "+to[0]))
	m.NextAttempt = due
	if err := q.Put(m); err != nil {
		t.Fatal(err)
	}
	return m.ID
}

func claim(t *testing.T, q *Queue) (*Message, time.Duration) {
	t.Helper()
	m, wait, err := q.Claim(time.Now())
	if err != nil {
		t.Fatal(err)
	}
	return m, wait
}

func size(t *testing.T, q *Queue) int {
	t.Helper()
	list, err := q.List()
	if err != nil {
		t.Fatal(err)
	}
	return len(list)
}

func TestClaimOrder(t *testing.T) {
	t.Parallel()
	q := open(t, filepath.Join(t.TempDir(), "q"))
	now := time.Now()
	put(t, q, now.Add(time.Hour), "later@x.fr")
	second := put(t, q, now.Add(-time.Minute), "second@x.fr")
	first := put(t, q, now.Add(-time.Hour), "first@x.fr")

	m, _ := claim(t, q)
	if m == nil || m.ID != first || string(m.Body) != "body of first@x.fr" {
		t.Fatalf("first claim = %+v", m)
	}
	if m, _ = claim(t, q); m == nil || m.ID != second {
		t.Fatalf("second claim = %+v", m)
	}
	m, wait := claim(t, q)
	if m != nil || wait < 59*time.Minute || wait > time.Hour {
		t.Fatalf("third claim = %+v, wait %s", m, wait)
	}
	q.Release(first)
	if m, _ = claim(t, q); m == nil || m.ID != first {
		t.Fatalf("claim after release = %+v", m)
	}
}

func TestSave(t *testing.T) {
	t.Parallel()
	q := open(t, filepath.Join(t.TempDir(), "q"))
	put(t, q, time.Now(), "a@x.fr", "b@x.fr")

	m, _ := claim(t, q)
	m.Recipients = m.Recipients[1:]
	m.NextAttempt = time.Now().Add(time.Hour)
	if err := q.Save(&m.Envelope, nil); err != nil {
		t.Fatal(err)
	}
	if next, wait := claim(t, q); next != nil || wait == 0 {
		t.Fatalf("deferred message was claimed: %+v, wait %s", next, wait)
	}

	if err := q.Retry(m.ID); err != nil {
		t.Fatal(err)
	}
	m, _ = claim(t, q)
	if m == nil || len(m.Pending()) != 1 || m.Pending()[0] != "b@x.fr" {
		t.Fatalf("claim after retry = %+v", m)
	}

	// A failed message is kept but not scheduled, and the bounce is queued.
	m.Recipients[0].Failed = true
	m.FailedAt = time.Now()
	if err := q.Save(&m.Envelope, q.New(NewID(), "", []string{"admin@x.fr"}, nil)); err != nil {
		t.Fatal(err)
	}
	bounce, _ := claim(t, q)
	if bounce == nil || bounce.Pending()[0] != "admin@x.fr" {
		t.Fatalf("bounce = %+v", bounce)
	}
	bounce.Recipients = nil
	if err := q.Save(&bounce.Envelope, nil); err != nil {
		t.Fatal(err)
	}
	if next, wait := claim(t, q); next != nil || wait != 0 || size(t, q) != 1 {
		t.Fatalf("claim = %+v, wait %s, size %d", next, wait, size(t, q))
	}

	if n, err := q.Purge(time.Now().Add(-time.Minute)); n != 0 || err != nil {
		t.Fatalf("early purge = %d, %v", n, err)
	}
	if n, err := q.Purge(time.Now()); n != 1 || err != nil || size(t, q) != 0 {
		t.Fatalf("purge = %d, %v", n, err)
	}
}

func TestEditErrors(t *testing.T) {
	t.Parallel()
	q := open(t, filepath.Join(t.TempDir(), "q"))
	id := put(t, q, time.Now(), "a@x.fr")
	claim(t, q)
	if err := q.Retry(id); !errors.Is(err, ErrBusy) {
		t.Errorf("retry: %v", err)
	}
	if err := q.Delete(id); !errors.Is(err, ErrBusy) {
		t.Errorf("delete: %v", err)
	}
	q.Release(id)
	if err := q.Delete(id); err != nil || size(t, q) != 0 {
		t.Errorf("delete after release: %v", err)
	}
	if err := q.Delete(id); !errors.Is(err, ErrNotFound) {
		t.Errorf("second delete: %v", err)
	}
	if m, wait := claim(t, q); m != nil || wait != 0 {
		t.Errorf("claim after delete = %+v, %s", m, wait)
	}
}

func TestReopen(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "q")
	q := open(t, path)
	id := put(t, q, time.Now(), "a@x.fr")
	claim(t, q)
	if _, err := Open(path, time.Hour); err == nil {
		t.Fatal("the queue was opened twice")
	}
	q.Close()

	// The reservation is not persistent: the message is tried again.
	q = open(t, path)
	if m, _ := claim(t, q); m == nil || m.ID != id || string(m.Body) != "body of a@x.fr" {
		t.Fatalf("claim = %+v", m)
	}
}
