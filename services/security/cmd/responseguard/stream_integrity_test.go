package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"local/security/internal/inspect"
)

func TestImageAndToolIntegrity(t *testing.T) {
	frame := func(v string) string { return "data: " + v + "\r\n\r\n" }
	pixels := strings.Repeat("YWJj", 550000)
	image := `{"type":"image_generation_call","result":"` + pixels + `"}`
	completed := func(items string) string {
		return frame(`{"type":"response.completed","response":{"status":"completed","output":[` + items + `]}}`)
	}
	custom := `{"type":"custom_tool_call","name":"note","status":"incomplete","input":"sample"}`
	block := frame(`{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","name":"lookup","input":{}}}`) + frame(`{"type":"content_block_stop","index":0}`)
	delta := frame(`{"type":"message_delta","delta":{"stop_reason":"tool_use"}}`)
	for _, tc := range []struct {
		name, path, body string
		want             int
	}{
		{"image", "responses", completed(image), 200},
		{"image after headers", "responses", frame(`{"type":"response.created"}`) + completed(image), 200},
		{"image partial", "responses", frame(`{"type":"response.image_generation_call.partial_image","partial_image_b64":"` + pixels + `"}`), 200},
		{"mixed", "responses", completed(image + "," + custom), 502},
		{"large text", "responses", frame(`{"type":"response.output_text.delta","delta":"` + pixels + `"}`), 502},
		{"custom", "responses", `{"status":"completed","output":[` + custom + `]}`, 502},
		{"failed custom", "responses", completed(strings.Replace(custom, "incomplete", "failed", 1)), 502},
		{"missing stop", "messages", block, 502},
		{"delta without stop", "messages", block + delta, 502},
		{"complete", "messages", block + delta + frame(`{"type":"message_stop"}`), 200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mt := "text/event-stream"
				if strings.HasPrefix(tc.body, "{") {
					mt = "application/json"
				}
				w.Header().Set("Content-Type", mt)
				io.WriteString(w, tc.body)
			}))
			defer server.Close()
			u, _ := url.Parse(server.URL)
			for _, mode := range []string{"tool-buffer", "buffer-all"} {
				if mode == "buffer-all" && tc.name == "large text" {
					continue
				}
				g := guard{upstream: u, client: server.Client(), streamMode: mode, policy: inspect.Policy{Mode: "heuristic", Action: "block-high"}, budget: newMemBudget(32 << 20), circuit: newBreaker("", "fixture", 2, true, 0)}
				w := httptest.NewRecorder()
				g.ServeHTTP(w, httptest.NewRequest("POST", "/v1/"+tc.path, strings.NewReader("{}")))
				if w.Code != tc.want || (tc.want == 200 && w.Body.String() != tc.body) || (tc.want != 200 && (strings.Contains(w.Body.String(), "data:") || strings.Contains(w.Body.String(), "sample"))) {
					t.Fatalf("%s: HTTP %d, returned %d bytes", mode, w.Code, w.Body.Len())
				}
				if n := g.budget.used.Load(); n != 0 {
					t.Fatalf("%s retained %d bytes", mode, n)
				}
			}
		})
	}
}
