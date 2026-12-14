package events

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestDelivery(t *testing.T) {
	t.Setenv("ALERT_TOKEN", "test")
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
	if send(s.Client(), s.URL, []byte("{}")) != nil {
		t.Fatal("delivery failed")
	}
	if send(s.Client(), s.URL+"/failed", []byte("{}")) == nil {
		t.Fatal("accepted failed delivery")
	}
}
