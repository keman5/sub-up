package events

import (
	"net/http"
	"net/http/httptest"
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
	delivered, failed, dropped := rep.Stats()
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
	_, failed, _ := rep.Stats()
	if failed != 1 {
		t.Fatalf("expected failed=1, got %d", failed)
	}
}

func TestNewWithOptionsRejectsInsecureURL(t *testing.T) {
	if _, err := NewWithOptions("src", "http://insecure.example/hook", "", nil, time.Millisecond); err == nil {
		t.Fatal("expected http:// webhook to be rejected")
	}
}
