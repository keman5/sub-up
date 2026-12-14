package events

import (
	"bytes"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestDelivery(t *testing.T) {
	s := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test" {
			t.Error("missing authorization")
		}
		if r.URL.Path == "/failed" {
			w.WriteHeader(503)
			return
		}
		w.WriteHeader(202)
	}))
	defer s.Close()
	if send(s.Client(), s.URL, "test", []byte("{}")) != nil {
		t.Fatal("delivery failed")
	}
	if send(s.Client(), s.URL+"/failed", "test", []byte("{}")) == nil {
		t.Fatal("accepted failed delivery")
	}
}

func TestReporterCloseFlushesAllQueuedEventsAndRetries(t *testing.T) {
	var received atomic.Int64
	var attempts atomic.Int64
	s := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := attempts.Add(1)
		// Fail the very first delivery attempt to exercise retry logic.
		if n == 1 {
			w.WriteHeader(503)
			return
		}
		received.Add(1)
		w.WriteHeader(202)
	}))
	defer s.Close()

	rep, err := NewWithOptions("canaryprobe/test", s.URL, "tok", s.Client(), 5*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 6; i++ {
		rep.Emit("canary_alert", "target")
	}
	if err := rep.Close(5 * time.Second); err != nil {
		t.Fatalf("expected clean flush, got %v", err)
	}
	delivered, failed, dropped, _ := rep.Stats()
	if received.Load() != 6 || delivered != 6 || failed != 0 || dropped != 0 {
		t.Fatalf("expected 6/6 delivered, got received=%d delivered=%d failed=%d dropped=%d", received.Load(), delivered, failed, dropped)
	}
}

func TestReporterCloseReportsPermanentDeliveryFailure(t *testing.T) {
	s := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(500)
	}))
	defer s.Close()

	rep, err := NewWithOptions("canaryprobe/test", s.URL, "tok", s.Client(), 2*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	rep.Emit("canary_poison_detected", "pool-a")
	if err := rep.Close(5 * time.Second); err == nil {
		t.Fatal("expected Close to return error when webhook delivery failed")
	}
	_, failed, _, _ := rep.Stats()
	if failed != 1 {
		t.Fatalf("expected failed=1, got %d", failed)
	}
}

func TestPersistentSpoolReplaysOnRecoveryAndSkipsHeartbeats(t *testing.T) {
	var allow atomic.Bool
	var received atomic.Int64
	s := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !allow.Load() {
			w.WriteHeader(503)
			return
		}
		received.Add(1)
		w.WriteHeader(202)
	}))
	defer s.Close()

	spool := t.TempDir() + "/alerts.spool.ndjson"
	rep1, err := NewWithConfig(Options{
		Source:         "responseguard/vps1/pool-a",
		Dest:           s.URL,
		Token:          "tok",
		SpoolPath:      spool,
		Client:         s.Client(),
		RetryWait:      2 * time.Millisecond,
		ReplayInterval: 50 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	// Webhook is down: high-priority alert must spool to disk; heartbeat must NOT spool.
	rep1.Emit("heuristic_blocked", "heuristic:download_and_exec")
	rep1.Emit("heartbeat", "ok")
	_ = rep1.Close(5 * time.Second)

	_, _, _, spooled := rep1.Stats()
	if spooled != 1 {
		t.Fatalf("expected exactly 1 spooled alert (not heartbeat), got %d", spooled)
	}

	// Webhook recovers and a new reporter starts -> replays the spooled alert automatically!
	allow.Store(true)
	rep2, err := NewWithConfig(Options{
		Source:         "responseguard/vps1/pool-a",
		Dest:           s.URL,
		Token:          "tok",
		SpoolPath:      spool,
		Client:         s.Client(),
		RetryWait:      2 * time.Millisecond,
		ReplayInterval: 50 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := rep2.Close(5 * time.Second); err != nil {
		t.Fatalf("expected clean replay on recovery, got %v", err)
	}
	if received.Load() != 1 {
		t.Fatalf("expected spooled alert to be replayed once, got %d", received.Load())
	}
}

func TestSpoolPersistsBeforeDeliveryAndHasOneOwner(t *testing.T) {
	gate := make(chan struct{})
	started := make(chan struct{}, 1)
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case started <- struct{}{}:
		default:
		}
		<-gate
		w.WriteHeader(503)
	}))
	defer server.Close()
	released := false
	defer func() {
		if !released {
			close(gate)
		}
	}()
	opts := Options{Dest: server.URL, Client: server.Client(), SpoolPath: t.TempDir() + "/test.ndjson", RetryWait: time.Millisecond}
	rep, err := NewWithConfig(opts)
	if err != nil {
		t.Fatal(err)
	}
	if second, err := NewWithConfig(opts); err == nil {
		second.Close(time.Second)
		t.Fatal("second spool owner accepted")
	}
	for _, code := range []string{"falco_alert", "channel_isolated", "file_changed"} {
		rep.Emit(code, "sample")
	}
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("webhook never called")
	}
	if rep.Close(10*time.Millisecond) == nil {
		t.Fatal("expected flush timeout")
	}
	raw, err := os.ReadFile(opts.SpoolPath)
	if err != nil || bytes.Count(raw, []byte("\n")) != 3 {
		t.Fatalf("unfinished alerts not durable: %s %v", raw, err)
	}
	close(gate)
	released = true
	if rep.Close(3*time.Second) == nil {
		t.Fatal("expected delivery error")
	}
	restarted, err := NewWithConfig(opts)
	if err != nil {
		t.Fatal(err)
	}
	if restarted.Close(3*time.Second) == nil {
		t.Fatal("expected replay failure")
	}
	if pending, failed := restarted.Backlog(); pending != 3 || failed != 3 {
		t.Fatalf("pending=%d replay failures=%d", pending, failed)
	}
}

func TestNewWithOptionsRejectsInsecureURL(t *testing.T) {
	if _, err := NewWithOptions("src", "http://insecure.example/hook", "", nil, time.Millisecond); err == nil {
		t.Fatal("expected http:// webhook to be rejected")
	}
}

func TestDeliveryFailureLogsNeverLeakWebhookURLOrQuerySecret(t *testing.T) {
	// Start and immediately close a TLS server so every delivery fails with *url.Error.
	s := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	deadURL := s.URL + "/hook?secret=TOP_SECRET_QUERY_TOKEN_999"
	client := s.Client()
	s.Close()

	var logBuf bytes.Buffer
	origOut := log.Writer()
	log.SetOutput(&logBuf)
	defer log.SetOutput(origOut)

	rep, err := NewWithOptions("responseguard/demo", deadURL, "BEARER_SECRET_888", client, 2*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	rep.Emit("heuristic_blocked", "heuristic:download_and_exec")
	_ = rep.Close(5 * time.Second)

	logged := logBuf.String()
	for _, secret := range []string{"TOP_SECRET_QUERY_TOKEN_999", "BEARER_SECRET_888", "/hook?secret="} {
		if strings.Contains(logged, secret) {
			t.Fatalf("webhook log leaked sensitive material %q: %s", secret, logged)
		}
	}
}
