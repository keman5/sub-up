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
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

var Version = "dev"

const (
	maxSpoolLines = 2000
	maxSpoolBytes = 2 << 20 // 2 MiB cap on disk spool
)

type Event struct {
	ID, Source, Version, Code, Subject string
	UTC                                time.Time
}

type queuedEvent struct {
	code      string
	data      []byte
	highPrio  bool
	durable   bool
	replay    bool
	attempted bool
}

// Options configures Reporter delivery, retry backoff, and optional persistent disk spooling.
type Options struct {
	Source         string
	Dest           string
	Token          string
	SpoolPath      string // Optional NDJSON spool file for persisting undelivered non-heartbeat alerts
	Client         *http.Client
	RetryWait      time.Duration
	ReplayInterval time.Duration
}

type Reporter struct {
	source         string
	dest           string
	token          string
	spoolPath      string
	client         *http.Client
	retryWait      time.Duration
	replayInterval time.Duration

	mu           sync.Mutex
	lockFile     *os.File
	pending      []*queuedEvent
	pendingBytes int
	replayFailed atomic.Int64
	closed       bool
	highQueue    chan queuedEvent
	normalQueue  chan queuedEvent
	notify       chan struct{}
	stopCh       chan struct{}
	done         chan struct{}

	delivered atomic.Int64
	failed    atomic.Int64
	dropped   atomic.Int64
	spooled   atomic.Int64
}

func New(source string) *Reporter {
	r, err := NewWithConfig(Options{
		Source:    source,
		Dest:      os.Getenv("ALERT_WEBHOOK"),
		Token:     os.Getenv("ALERT_TOKEN"),
		SpoolPath: os.Getenv("ALERT_SPOOL_FILE"),
	})
	if err != nil {
		log.Fatal(err)
	}
	return r
}

// NewWithOptions preserves backwards compatibility for existing callers/tests.
func NewWithOptions(source, dest, token string, client *http.Client, retryWait time.Duration) (*Reporter, error) {
	return NewWithConfig(Options{
		Source:    source,
		Dest:      dest,
		Token:     token,
		Client:    client,
		RetryWait: retryWait,
	})
}

// NewWithConfig constructs a Reporter with priority lanes and optional persistent disk spool.
func NewWithConfig(opts Options) (*Reporter, error) {
	r := &Reporter{
		source:         opts.Source,
		dest:           opts.Dest,
		token:          opts.Token,
		spoolPath:      strings.TrimSpace(opts.SpoolPath),
		retryWait:      opts.RetryWait,
		replayInterval: opts.ReplayInterval,
	}
	if r.dest == "" {
		log.Print("ALERT_WEBHOOK unset: local logs only")
		return r, nil
	}
	u, err := url.Parse(r.dest)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil {
		return nil, errors.New("invalid HTTPS alert destination")
	}
	if opts.Client == nil {
		opts.Client = &http.Client{
			Timeout: 5 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		}
	}
	if r.retryWait <= 0 {
		r.retryWait = time.Second
	}
	if r.replayInterval <= 0 {
		r.replayInterval = 30 * time.Second
	}
	if r.spoolPath != "" {
		if err := r.openSpool(); err != nil {
			return nil, err
		}
	}
	r.client = opts.Client
	r.highQueue = make(chan queuedEvent, 256)
	r.normalQueue = make(chan queuedEvent, 256)
	r.notify = make(chan struct{}, 1)
	r.stopCh = make(chan struct{})
	r.done = make(chan struct{})
	go r.worker()
	return r, nil
}

func isHighPriority(code string) bool {
	switch code {
	case "heuristic_blocked",
		"indicator_blocked",
		"channel_isolated",
		"isolation_persist_failed",
		"canary_poison_detected",
		"canary_channel_isolated",
		"canary_quarantine_failed",
		"proc_masquerade",
		"proc_tmp_exec",
		"proc_deleted_exec",
		"baseline_tampered",
		"falco_alert",
		"falco_inactive",
		"falco_feed_lost",
		"falco_parse_failed":
		return true
	default:
		return false
	}
}

func (r *Reporter) signalWorker() {
	select {
	case r.notify <- struct{}{}:
	default:
	}
}

func (r *Reporter) popNext() (*queuedEvent, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, high := range []bool{true, false} {
		for _, ev := range r.pending {
			if ev.highPrio == high && !ev.attempted {
				ev.attempted = true
				return ev, true
			}
		}
		queue := r.normalQueue
		if high {
			queue = r.highQueue
		}
		select {
		case ev := <-queue:
			return &ev, true
		default:
		}
	}
	return nil, false
}

func (r *Reporter) worker() {
	defer close(r.done)
	if r.lockFile != nil {
		defer r.lockFile.Close()
	}
	ticker := time.NewTicker(r.replayInterval)
	defer ticker.Stop()
	stopping := false
	for {
		if ev, ok := r.popNext(); ok {
			r.handleQueued(ev)
			continue
		}
		if stopping {
			return
		}
		select {
		case <-r.stopCh:
			stopping = true
		case <-r.notify:
		case <-ticker.C:
			r.mu.Lock()
			for _, ev := range r.pending {
				if ev.attempted {
					ev.replay = true
					ev.attempted = false
				}
			}
			r.mu.Unlock()
		}
	}
}

func (r *Reporter) handleQueued(ev *queuedEvent) {
	if r.deliverWithRetry(ev.data) != nil {
		r.failed.Add(1)
		if ev.replay {
			r.replayFailed.Add(1)
		}
		return
	}
	r.delivered.Add(1)
	if ev.durable {
		r.mu.Lock()
		defer r.mu.Unlock()
		if err := r.acknowledge(ev); err != nil {
			r.failed.Add(1)
			log.Printf("cannot persist webhook acknowledgment: %v", err)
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
			log.Printf("webhook failed, attempt %d/3: %s", attempt, sanitizeDeliveryError(err))
			if attempt < 3 {
				time.Sleep(time.Duration(attempt) * r.retryWait)
			}
		}
	}
	return lastErr
}

// sanitizeDeliveryError strips *url.Error and any URL/query/credential details
// before writing webhook delivery failures to logs.
func sanitizeDeliveryError(err error) string {
	if err == nil {
		return ""
	}
	var ue *url.Error
	if errors.As(err, &ue) {
		if ue.Timeout() {
			return "timeout"
		}
		return "transport_error"
	}
	return err.Error()
}

func send(client *http.Client, dest, token string, data []byte) error {
	req, err := http.NewRequest("POST", dest, bytes.NewReader(data))
	if err != nil {
		return errors.New("request_build_error")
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
		return errors.New("webhook_http_rejected")
	}
	return nil
}

// Backlog reports outstanding durable events and failed replay attempts.
func (r *Reporter) Backlog() (int, int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.pending), r.replayFailed.Load()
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
	if r.highQueue == nil || r.closed {
		return eventID
	}
	ev := queuedEvent{code: code, data: data, highPrio: isHighPriority(code)}
	if code != "heartbeat" && r.spoolPath != "" {
		if err := r.enqueueDurable(&ev); err == nil {
			r.spooled.Add(1)
			r.signalWorker()
			return eventID
		} else {
			// Still attempt live delivery if the disk is unavailable.
			r.failed.Add(1)
			log.Printf("webhook persistence failed: %v", err)
		}
	}
	target := r.normalQueue
	if ev.highPrio {
		target = r.highQueue
	}
	select {
	case target <- ev:
		r.signalWorker()
	default:
		// No durable copy was accepted.
		r.dropped.Add(1)
		log.Print("webhook queue full: local event only")
	}
	return eventID
}

// Close stops accepting new webhook events and waits up to timeout for all queued
// events to finish delivery (including retries).
func (r *Reporter) Close(timeout time.Duration) error {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	if r.highQueue == nil {
		r.mu.Unlock()
		return nil
	}
	if !r.closed {
		r.closed = true
		close(r.stopCh)
	}
	done := r.done
	r.mu.Unlock()

	if timeout <= 0 {
		timeout = 15 * time.Second
	}
	select {
	case <-done:
		if r.failed.Load() > 0 || r.dropped.Load() > 0 || len(r.pending) > 0 {
			return errors.New("one or more webhook events failed delivery")
		}
		return nil
	case <-time.After(timeout):
		return errors.New("timed out flushing webhook queue")
	}
}

func (r *Reporter) Stats() (delivered, failed, dropped, spooled int64) {
	if r == nil {
		return 0, 0, 0, 0
	}
	return r.delivered.Load(), r.failed.Load(), r.dropped.Load(), r.spooled.Load()
}
