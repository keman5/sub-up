package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestProtocols(t *testing.T) {
	for _, row := range []struct {
		body string
		tool bool
	}{
		{`{"output":[{"type":"message","text":"tool_calls"}]}`, false},
		{`{"choices":[{"message":{"tool_calls":[{}]}}]}`, true},
		{`{"output":[{"type":"function_call","arguments":"{}"}]}`, true},
		{`{"output":[{"type":"custom_tool_call"}]}`, true},
		{`{"content":[{"type":"tool_use"}]}`, true},
		{`[{"candidates":[{"content":{"parts":[{"functionCall":{"name":"test"}}]}}]}]`, true},
	} {
		got, err := inspect("application/json; charset=utf-8", []byte(row.body))
		if err != nil || got.tool != row.tool {
			t.Errorf("%s: tool=%v err=%v", row.body, got.tool, err)
		}
	}
}

func TestGateway(t *testing.T) {
	var count int
	var body string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		count++
		if r.URL.Path != "/v1/responses" || r.Header.Get("Authorization") != "Bearer demo" {
			t.Error("incorrect forwarding")
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(w, body)
	}))
	defer upstream.Close()
	u, _ := url.Parse(upstream.URL)
	var codes []string
	path := filepath.Join(t.TempDir(), "demo.isolated")
	g := &guard{upstream: u, client: upstream.Client(), mode: "strict", circuit: &breaker{path: path}, emit: func(code, subject string) { codes = append(codes, code) }, slots: make(chan struct{}, 2)}
	run := func(status int) {
		req := httptest.NewRequest("POST", "/v1/responses", strings.NewReader("{}"))
		req.Header.Set("Authorization", "Bearer demo")
		w := httptest.NewRecorder()
		g.ServeHTTP(w, req)
		if w.Code != status {
			t.Fatalf("got %d want %d", w.Code, status)
		}
		if status == 200 && w.Body.String() != body {
			t.Fatal("altered response")
		}
		if status != 200 && strings.Contains(w.Body.String(), "data:") {
			t.Fatal("leaked upstream data")
		}
	}
	body = "data: {\"type\":\"response.output_text.delta\",\"delta\":\"test\"}\r\n\r\n"
	run(200)
	body += "data: {\"type\":\"response.function_call_arguments.delta\",\"delta\":\"demo-\"}\n\ndata: {\"type\":\"response.function_call_arguments.delta\",\"delta\":\"marker\"}\n\n"
	run(403)
	if codes[0] != "tool_blocked" {
		t.Fatal(codes)
	}
	g.mode = "indicators"
	g.indicators = []string{"demo-marker", "other-marker"}
	run(403)
	run(403)
	if g.circuit.blocked() {
		t.Fatal("retry isolated channel")
	}
	body = strings.Replace(body, "demo-", "other-", 1)
	run(403)
	if _, err := os.Stat(path); err != nil {
		t.Fatal(err)
	}
	run(503)
	if count != 5 {
		t.Fatal("isolated request reached provider")
	}
}

func TestMalformed(t *testing.T) {
	for _, bad := range []string{"data: not-json\n\n", "data: {}\n", "data: [DONE]\n\n", ""} {
		if _, err := inspect("text/event-stream", []byte(bad)); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
	b := breaker{}
	now := time.Now()
	_, _ = b.hit("a", now)
	if trip, _ := b.hit("b", now.Add(6*time.Minute)); trip {
		t.Fatal("stale signal")
	}
}

func TestPolicyIgnoresAdjacentText(t *testing.T) {
	res, err := inspect("application/json", []byte(`{"content":[{"type":"text","text":"demo-marker"},{"type":"tool_use","input":{"file":"readme"}}]}`))
	if err != nil || !res.tool || res.match([]string{"demo-marker"}) != "" {
		t.Fatal("ordinary text affected the circuit")
	}
}

func TestNoBypass(t *testing.T) {
	g := &guard{}
	for _, path := range []string{"/v1/other", "/v1/responses"} {
		r := httptest.NewRequest("POST", path, nil)
		if path == "/v1/responses" {
			r.Header.Set("Upgrade", "websocket")
		}
		w := httptest.NewRecorder()
		g.ServeHTTP(w, r)
		if w.Code != 403 {
			t.Fatal(path, w.Code)
		}
	}
}
