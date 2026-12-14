package events

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

// Lock a stable sibling: the NDJSON file itself is replaced on every commit.
func (r *Reporter) openSpool() error {
	dir := filepath.Dir(r.spoolPath)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	lock, err := os.OpenFile(r.spoolPath+".lock", os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	if err = syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		lock.Close()
		return fmt.Errorf("lock webhook spool %q: %w", r.spoolPath, err)
	}
	if err = r.loadSpool(); err != nil {
		lock.Close()
		return err
	}
	r.lockFile = lock
	return nil
}

func (r *Reporter) loadSpool() error {
	f, err := os.Open(r.spoolPath)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	defer f.Close()
	s := bufio.NewScanner(f)
	s.Buffer(nil, maxSpoolBytes+1)
	for s.Scan() {
		if len(s.Bytes()) == 0 {
			continue
		}
		var event Event
		if json.Unmarshal(s.Bytes(), &event) != nil || event.Code == "" {
			return errors.New("invalid webhook spool record")
		}
		r.pendingBytes += len(s.Bytes()) + 1
		if len(r.pending) >= maxSpoolLines || r.pendingBytes > maxSpoolBytes {
			return errors.New("existing webhook spool exceeds capacity")
		}
		r.pending = append(r.pending, &queuedEvent{code: event.Code, data: append([]byte(nil), s.Bytes()...), highPrio: isHighPriority(event.Code), durable: true, replay: true})
	}
	return s.Err()
}

// Caller holds r.mu. A failed write leaves the last committed backlog untouched.
func (r *Reporter) enqueueDurable(ev *queuedEvent) error {
	size := len(ev.data) + 1
	if len(r.pending) >= maxSpoolLines || r.pendingBytes+size > maxSpoolBytes {
		return errors.New("webhook spool full")
	}
	ev.durable = true
	next := append(r.pending, ev)
	if err := r.commitSpool(next); err != nil {
		ev.durable = false
		return err
	}
	r.pending = next
	r.pendingBytes += size
	return nil
}

func (r *Reporter) acknowledge(ev *queuedEvent) error {
	next := make([]*queuedEvent, 0, len(r.pending))
	for _, item := range r.pending {
		if item != ev {
			next = append(next, item)
		}
	}
	if err := r.commitSpool(next); err != nil {
		return err
	}
	r.pending = next
	r.pendingBytes -= len(ev.data) + 1
	return nil
}

func (r *Reporter) commitSpool(next []*queuedEvent) error {
	dir := filepath.Dir(r.spoolPath)
	f, err := os.CreateTemp(dir, ".alerts-*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	defer f.Close()
	w := bufio.NewWriter(f)
	for _, item := range next {
		if _, err = w.Write(item.data); err != nil {
			return err
		}
		if err = w.WriteByte('\n'); err != nil {
			return err
		}
	}
	if err = w.Flush(); err != nil {
		return err
	}
	if err = f.Sync(); err != nil {
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	return os.Rename(f.Name(), r.spoolPath)
}
