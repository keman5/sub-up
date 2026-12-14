// Package events only accepts operator labels and predefined event codes.
// Never send response bodies, commands, environment variables or credentials.
package events

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"net/url"
	"os"
	"sync"
	"sync/atomic"
	"time"
)

var Version = "dev"

type Event struct {
	ID, Source, Version, Code, Subject string
	UTC                                time.Time
}

type Reporter struct {
	source    string
	dest      string
	token     string
	client    *http.Client
	retryWait time.Duration

	mu        sync.Mutex
	closed    bool
	queue     chan []byte
	done      chan struct{}
	delivered atomic.Int64
	failed    atomic.Int64
	dropped   atomic.Int64
}

func New(source string) *Reporter {
	dest := os.Getenv("ALERT_WEBHOOK")
	token := os.Getenv("ALERT_TOKEN")
	r, err := NewWithOptions(source, dest, token, nil, time.Second)
	if err != nil {
		log.Fatal(err)
	}
	return r
}

// NewWithOptions constructs a Reporter with explicit destination, token, HTTP client,
// and base retry backoff (useful for reliable CLI shutdown and testing).
func NewWithOptions(source, dest, token string, client *http.Client, retryWait time.Duration) (*Reporter, error) {
	r := &Reporter{
		source:    source,
		dest:      dest,
		token:     token,
		retryWait: retryWait,
	}
	if dest == "" {
		log.Print("ALERT_WEBHOOK unset: local logs only")
		return r, nil
	}
	u, err := url.Parse(dest)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil {
		return nil, errors.New("invalid HTTPS alert destination")
	}
	if client == nil {
		client = &http.Client{
			Timeout: 5 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		}
	}
	if retryWait <= 0 {
		retryWait = time.Second
	}
	r.client = client
	r.retryWait = retryWait
	r.queue = make(chan []byte, 256)
	r.done = make(chan struct{})
	go r.worker()
	return r, nil
}

func (r *Reporter) worker() {
	defer close(r.done)
	for data := range r.queue {
		if r.deliverWithRetry(data) != nil {
			r.failed.Add(1)
		} else {
			r.delivered.Add(1)
		}
	}
}

func (r *Reporter) deliverWithRetry(data []byte) error {
	var lastErr error
	for attempt := 1; attempt <= 3; attempt++ {
		if err := send(r.client, r.dest, r.token, data); err == nil {
			return nil
		} else {
			lastErr = err
			log.Printf("webhook failed, attempt %d/3: %v", attempt, err)
			if attempt < 3 {
				time.Sleep(time.Duration(attempt) * r.retryWait)
			}
		}
	}
	return lastErr
}

func send(client *http.Client, dest, token string, data []byte) error {
	req, err := http.NewRequest("POST", dest, bytes.NewReader(data))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return errors.New("webhook rejected event")
	}
	return nil
}

func (r *Reporter) Emit(code, subject string) {
	_ = r.EmitID(code, subject)
}

func (r *Reporter) EmitID(code, subject string) string {
	var id [12]byte
	if _, err := rand.Read(id[:]); err != nil {
		log.Print("event ID unavailable")
	}
	eventID := hex.EncodeToString(id[:])
	data, _ := json.Marshal(Event{eventID, r.source, Version, code, subject, time.Now().UTC()})
	log.Print(string(data))

	r.mu.Lock()
	defer r.mu.Unlock()
	if r.queue == nil || r.closed {
		return eventID
	}
	select {
	case r.queue <- data:
	default:
		r.dropped.Add(1)
		log.Print("webhook queue full: local event only")
	}
	return eventID
}

// Close stops accepting new webhook events and waits up to timeout for all queued
// events to finish delivery (including retries). Must be called before process exit
// in short-lived CLIs such as canaryprobe -once.
func (r *Reporter) Close(timeout time.Duration) error {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	if r.queue == nil {
		r.mu.Unlock()
		return nil
	}
	if !r.closed {
		r.closed = true
		close(r.queue)
	}
	done := r.done
	r.mu.Unlock()

	if timeout <= 0 {
		timeout = 15 * time.Second
	}
	select {
	case <-done:
		if r.failed.Load() > 0 || r.dropped.Load() > 0 {
			return errors.New("one or more webhook events failed delivery")
		}
		return nil
	case <-time.After(timeout):
		return errors.New("timed out flushing webhook queue")
	}
}

func (r *Reporter) Stats() (delivered, failed, dropped int64) {
	if r == nil {
		return 0, 0, 0
	}
	return r.delivered.Load(), r.failed.Load(), r.dropped.Load()
}
