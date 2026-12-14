package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"io"
	"log"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"runtime/debug"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"local/security/internal/events"
	"local/security/internal/forensics"
	"local/security/internal/inspect"
)

const (
	defaultMaxResponseMB = 16
	maxAllowedResponseMB = 64
	defaultConcurrency   = 32
	maxConcurrency       = 512
	defaultMaxMemoryMB   = 128
	maxSSEEventBytes     = 2 << 20
	maxForensicsCapture  = 128 << 10
	maxReadOnlyRespBytes = 4 << 20
	maxUpstreamErrorBody = 64 << 10
)

var (
	postEndpoint = regexp.MustCompile(`^/(v1/(responses(/compact)?|chat/completions|messages(/count_tokens)?)|v1(beta)?/models/[a-zA-Z0-9_.-]+:(streamGenerateContent|generateContent))$`)
	getEndpoint  = regexp.MustCompile(`^/(v1|v1beta)/models(/[a-zA-Z0-9_.:-]+)?$`)
)

// memBudget enforces a process-wide cap on buffered bytes so responseguard cannot
// starve Sub2API on shared hosts under high concurrency.
type memBudget struct {
	limit int64
	used  atomic.Int64
}

func newMemBudget(limitBytes int64) *memBudget {
	if limitBytes <= 0 {
		return nil
	}
	return &memBudget{limit: limitBytes}
}

func (m *memBudget) reserve(n int64) bool {
	if m == nil || n <= 0 {
		return true
	}
	for {
		cur := m.used.Load()
		if cur+n > m.limit {
			return false
		}
		if m.used.CompareAndSwap(cur, cur+n) {
			return true
		}
	}
}

func (m *memBudget) release(n int64) {
	if m == nil || n <= 0 {
		return
	}
	m.used.Add(-n)
}

type guard struct {
	channel         string
	upstream        *url.URL
	client          *http.Client
	policy          inspect.Policy
	streamMode      string // "tool-buffer" or "buffer-all"
	observeFailOpen bool   // only valid when policy.Action == ActionObserve
	blockStatus     int    // HTTP status for security blocks (default 400: deterministic client error in Sub2API)
	isolatedStatus  int    // HTTP status when channel is isolated (default 503)
	maxResponse     int64
	budget          *memBudget
	circuit         *breaker
	emit            func(string, string) string
	forensics       *forensics.Writer
	slots           chan struct{}
}

// reject writes a deterministic JSON error that avoids Sub2API shouldFailoverOn400
// compatibility keywords (model_not_found, tools, tool_use, thinking, signature, beta).
func reject(w http.ResponseWriter, code int) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_, _ = io.WriteString(w, `{"error":{"type":"guard_policy_error","code":"gateway_security_policy","message":"Response blocked by security policy"}}`)
}

func isAllowedRoute(method, path string) (readOnly bool, ok bool) {
	if method == "POST" && postEndpoint.MatchString(path) {
		return false, true
	}
	if method == "GET" && getEndpoint.MatchString(path) {
		return true, true
	}
	return false, false
}

func isAllowedListenIP(ip net.IP, allowPrivate bool) bool {
	if ip == nil {
		return false
	}
	if ip.IsLoopback() {
		return true
	}
	if !allowPrivate {
		return false
	}
	// Never allow unspecified (0.0.0.0 / ::) or public IPs even with -allow-private-listen.
	if ip.IsUnspecified() || ip.IsMulticast() {
		return false
	}
	return ip.IsPrivate()
}

func (g *guard) isObserveFailOpen() bool {
	return g.observeFailOpen && g.policy.Action == inspect.ActionObserve
}

func (g *guard) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Upgrade") != "" {
		reject(w, http.StatusForbidden)
		return
	}
	readOnly, ok := isAllowedRoute(r.Method, r.URL.Path)
	if !ok {
		reject(w, http.StatusForbidden)
		return
	}
	if g.circuit.blocked() {
		status := g.isolatedStatus
		if status == 0 {
			status = http.StatusServiceUnavailable
		}
		reject(w, status)
		return
	}
	select {
	case g.slots <- struct{}{}:
		defer func() { <-g.slots }()
	default:
		reject(w, http.StatusServiceUnavailable)
		return
	}
	if r.ContentLength > 32<<20 {
		reject(w, http.StatusRequestEntityTooLarge)
		return
	}

	target := *g.upstream
	target.Path = strings.TrimSuffix(target.Path, "/") + r.URL.Path
	target.RawQuery = r.URL.RawQuery

	var body io.Reader
	if r.Method == "POST" {
		body = http.MaxBytesReader(w, r.Body, 32<<20)
	}
	req, err := http.NewRequestWithContext(r.Context(), r.Method, target.String(), body)
	if err != nil {
		reject(w, http.StatusBadRequest)
		return
	}
	if r.Method == "POST" {
		req.ContentLength = r.ContentLength
	}
	copyRequestHeaders(req.Header, r.Header)
	req.Header.Set("Accept-Encoding", "identity")

	resp, err := g.client.Do(req)
	if err != nil {
		g.emitEvent("upstream_error", "transport")
		reject(w, http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode/100 != 2 {
		g.forwardUpstreamError(w, resp)
		return
	}

	ce := strings.TrimSpace(resp.Header.Get("Content-Encoding"))
	if ce != "" && !strings.EqualFold(ce, "identity") {
		g.emitEvent("inspection_failed", "encoding")
		reject(w, http.StatusBadGateway)
		return
	}

	mt, _, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if err != nil {
		g.emitEvent("inspection_failed", "media_type")
		reject(w, http.StatusBadGateway)
		return
	}

	if readOnly {
		if mt != "application/json" {
			g.emitEvent("inspection_failed", "media_type")
			reject(w, http.StatusBadGateway)
			return
		}
		g.handleReadOnlyJSON(w, resp)
		return
	}

	switch mt {
	case "application/json":
		g.handleBuffered(w, r, resp, mt)
	case "text/event-stream":
		if g.streamMode == "buffer-all" {
			g.handleBuffered(w, r, resp, mt)
		} else {
			g.handleToolBufferedSSE(w, r, resp)
		}
	default:
		g.emitEvent("inspection_failed", "media_type")
		reject(w, http.StatusBadGateway)
	}
}

// forwardUpstreamError preserves structured JSON error payloads (e.g. context_length_exceeded)
// so Sub2API and Coding Agents can perform automatic compaction and recovery without losing
// error semantics, while still bounding size and replacing non-JSON/HTML errors safely.
func (g *guard) forwardUpstreamError(w http.ResponseWriter, resp *http.Response) {
	status := resp.StatusCode
	if status < 400 || status > 599 {
		reject(w, http.StatusBadGateway)
		return
	}
	copySafeResponseHeaders(w.Header(), resp.Header)
	ce := strings.TrimSpace(resp.Header.Get("Content-Encoding"))
	mt, _, merr := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if (ce == "" || strings.EqualFold(ce, "identity")) && merr == nil && mt == "application/json" {
		data, reserved, ok := g.readAllBudgeted(resp.Body, maxUpstreamErrorBody)
		defer g.budget.release(reserved)
		if ok && len(data) > 0 && json.Valid(data) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			_, _ = w.Write(data)
			return
		}
	}
	reject(w, status)
}

func (g *guard) handleReadOnlyJSON(w http.ResponseWriter, resp *http.Response) {
	data, reserved, ok := g.readAllBudgeted(resp.Body, maxReadOnlyRespBytes)
	defer g.budget.release(reserved)
	if !ok {
		g.emitEvent("inspection_failed", "body")
		reject(w, http.StatusBadGateway)
		return
	}
	copySafeResponseHeaders(w.Header(), resp.Header)
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(data)
}

func (g *guard) readAllBudgeted(r io.Reader, limit int64) ([]byte, int64, bool) {
	var buf bytes.Buffer
	var reserved int64
	chunk := make([]byte, 32<<10)
	for {
		n, err := r.Read(chunk)
		if n > 0 {
			if int64(buf.Len()+n) > limit {
				return nil, reserved, false
			}
			if !g.budget.reserve(int64(n)) {
				g.emitEvent("inspection_failed", "memory_budget")
				return nil, reserved, false
			}
			reserved += int64(n)
			buf.Write(chunk[:n])
		}
		if err == io.EOF {
			return buf.Bytes(), reserved, true
		}
		if err != nil {
			return nil, reserved, false
		}
	}
}

func (g *guard) handleBuffered(w http.ResponseWriter, r *http.Request, resp *http.Response, mt string) {
	limit := g.effectiveMaxResponse()
	data, reserved, ok := g.readAllBudgeted(resp.Body, limit)
	defer g.budget.release(reserved)
	if !ok {
		g.emitEvent("inspection_failed", "body")
		reject(w, http.StatusBadGateway)
		return
	}
	insp, err := inspect.InspectBody(resp.Header.Get("Content-Type"), data)
	if err != nil {
		g.emitEvent("inspection_failed", "format")
		if g.isObserveFailOpen() {
			g.emitEvent("inspection_incomplete", "observe_passthrough_format")
			copySafeResponseHeaders(w.Header(), resp.Header)
			w.WriteHeader(resp.StatusCode)
			_, _ = w.Write(data)
			return
		}
		reject(w, http.StatusBadGateway)
		return
	}
	dec := g.policy.Evaluate(insp)
	if dec.Observed {
		g.handleDecision(r, resp, dec, data)
	}
	if !dec.Allowed {
		reject(w, g.statusForDecision(dec))
		return
	}
	// Enforce identical SSE tool-call completeness protection in buffer-all and tool-buffer modes.
	if mt == "text/event-stream" && insp.HasIncompleteTools() {
		g.emitEvent("inspection_failed", "truncated_tool")
		if !g.isObserveFailOpen() {
			reject(w, http.StatusBadGateway)
			return
		}
	}
	if g.circuit.blocked() {
		reject(w, http.StatusServiceUnavailable)
		return
	}
	copySafeResponseHeaders(w.Header(), resp.Header)
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(data)
}

func (g *guard) handleToolBufferedSSE(w http.ResponseWriter, r *http.Request, resp *http.Response) {
	limit := g.effectiveMaxResponse()
	reader := bufio.NewReaderSize(io.LimitReader(resp.Body, limit+1), 16<<10)
	flusher, _ := w.(http.Flusher)

	var (
		totalBytes     int64
		reservedBytes  int64
		headersSent    bool
		seenValidEvent bool
		buffering      bool
		pendingRaw     bytes.Buffer
		forensicsRaw   bytes.Buffer
		insp           = inspect.NewInspection()
	)
	defer func() {
		g.budget.release(reservedBytes)
	}()

	reserveDelta := func(n int64) bool {
		if !g.budget.reserve(n) {
			g.emitEvent("inspection_failed", "memory_budget")
			return false
		}
		reservedBytes += n
		return true
	}

	releaseDelta := func(n int64) {
		if n <= 0 {
			return
		}
		if n > reservedBytes {
			n = reservedBytes
		}
		g.budget.release(n)
		reservedBytes -= n
	}

	releasePending := func() {
		if pendingRaw.Len() > 0 {
			n := int64(pendingRaw.Len())
			pendingRaw.Reset()
			releaseDelta(n)
		}
	}

	sendHeaders := func() {
		if headersSent {
			return
		}
		copySafeResponseHeaders(w.Header(), resp.Header)
		w.WriteHeader(resp.StatusCode)
		headersSent = true
	}

	abortStream := func(status int) {
		releasePending()
		if !headersSent {
			reject(w, status)
			return
		}
		_, _ = io.WriteString(w, "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"guard_policy_error\",\"code\":\"gateway_security_policy\",\"message\":\"Response interrupted by security policy\"}}\n\n")
		if flusher != nil {
			flusher.Flush()
		}
	}

	flushPending := func() bool {
		if pendingRaw.Len() == 0 {
			return true
		}
		sendHeaders()
		if _, err := w.Write(pendingRaw.Bytes()); err != nil {
			releasePending()
			return false
		}
		if flusher != nil {
			flusher.Flush()
		}
		releasePending()
		return true
	}

	evaluateBuffered := func(requireComplete bool) bool {
		dec := g.policy.Evaluate(insp)
		if dec.Observed {
			evidence := pendingRaw.Bytes()
			if len(evidence) == 0 {
				evidence = forensicsRaw.Bytes()
			}
			g.handleDecision(r, resp, dec, evidence)
		}
		if !dec.Allowed {
			abortStream(g.statusForDecision(dec))
			return false
		}
		if requireComplete && insp.HasIncompleteTools() {
			g.emitEvent("inspection_failed", "truncated_tool")
			if !g.isObserveFailOpen() {
				abortStream(http.StatusBadGateway)
				return false
			}
		}
		if g.circuit.blocked() {
			abortStream(http.StatusServiceUnavailable)
			return false
		}
		if !flushPending() {
			return false
		}
		buffering = false
		insp = inspect.NewInspection()
		return true
	}

	var (
		rawEvent          bytes.Buffer
		dataPayload       bytes.Buffer
		eventReserved     int64
		firstLine         = true
	)
	resetEvent := func() {
		rawEvent.Reset()
		dataPayload.Reset()
		releaseDelta(eventReserved)
		eventReserved = 0
	}

	for {
		line, err := readSSELine(reader, maxSSEEventBytes)
		if err != nil && err != io.EOF {
			resetEvent()
			g.emitEvent("inspection_failed", "stream")
			abortStream(http.StatusBadGateway)
			return
		}
		if len(line) > 0 {
			totalBytes += int64(len(line))
			if totalBytes > limit {
				resetEvent()
				g.emitEvent("inspection_failed", "body")
				abortStream(http.StatusBadGateway)
				return
			}
			if forensicsRaw.Len() < maxForensicsCapture {
				rem := maxForensicsCapture - forensicsRaw.Len()
				add := len(line)
				if add > rem {
					add = rem
				}
				if !reserveDelta(int64(add)) {
					resetEvent()
					abortStream(http.StatusServiceUnavailable)
					return
				}
				forensicsRaw.Write(line[:add])
			}
			if firstLine {
				line = bytes.TrimPrefix(line, []byte{0xef, 0xbb, 0xbf})
				firstLine = false
			}
			if !reserveDelta(int64(len(line))) {
				resetEvent()
				abortStream(http.StatusServiceUnavailable)
				return
			}
			eventReserved += int64(len(line))
			rawEvent.Write(line)
			if rawEvent.Len() > maxSSEEventBytes {
				resetEvent()
				g.emitEvent("inspection_failed", "event_size")
				abortStream(http.StatusBadGateway)
				return
			}

			trimmed := bytes.TrimRight(line, "\r\n")
			if len(trimmed) == 0 {
				// Blank line terminates one SSE event.
				if dataPayload.Len() > 0 {
					if bytes.Equal(bytes.TrimSpace(dataPayload.Bytes()), []byte("[DONE]")) {
						if buffering {
							if !evaluateBuffered(true) {
								resetEvent()
								return
							}
						}
						if !seenValidEvent {
							resetEvent()
							g.emitEvent("inspection_failed", "format")
							abortStream(http.StatusBadGateway)
							return
						}
						sendHeaders()
						_, _ = w.Write(rawEvent.Bytes())
						if flusher != nil {
							flusher.Flush()
						}
					} else {
						evInfo, parseErr := insp.ParseEvent(dataPayload.Bytes())
						if parseErr != nil {
							g.emitEvent("inspection_failed", "format")
							if g.isObserveFailOpen() && !buffering {
								g.emitEvent("inspection_incomplete", "observe_passthrough_sse")
								sendHeaders()
								_, _ = w.Write(rawEvent.Bytes())
								if flusher != nil {
									flusher.Flush()
								}
								resetEvent()
								continue
							}
							resetEvent()
							abortStream(http.StatusBadGateway)
							return
						}
						seenValidEvent = true
						if evInfo.ResponseFailed && buffering {
							dec := g.policy.Evaluate(insp)
							if dec.Observed {
								g.handleDecision(r, resp, dec, pendingRaw.Bytes())
							}
							if !dec.Allowed {
								resetEvent()
								abortStream(g.statusForDecision(dec))
								return
							}
							// Discard any incomplete tool call events; forward the terminal failure event cleanly.
							releasePending()
							buffering = false
							insp = inspect.NewInspection()
							sendHeaders()
							_, _ = w.Write(rawEvent.Bytes())
							if flusher != nil {
								flusher.Flush()
							}
						} else if evInfo.IsTool || buffering {
							buffering = true
							if !reserveDelta(int64(rawEvent.Len())) {
								resetEvent()
								abortStream(http.StatusServiceUnavailable)
								return
							}
							pendingRaw.Write(rawEvent.Bytes())
							if evInfo.CompletesTool {
								if !evaluateBuffered(true) {
									resetEvent()
									return
								}
							}
						} else {
							if g.circuit.blocked() {
								resetEvent()
								abortStream(http.StatusServiceUnavailable)
								return
							}
							sendHeaders()
							if _, werr := w.Write(rawEvent.Bytes()); werr != nil {
								resetEvent()
								return
							}
							if flusher != nil {
								flusher.Flush()
							}
						}
					}
				} else if rawEvent.Len() > 0 {
					// Comment/keepalive frame without data payload.
					if buffering {
						if !reserveDelta(int64(rawEvent.Len())) {
							resetEvent()
							abortStream(http.StatusServiceUnavailable)
							return
						}
						pendingRaw.Write(rawEvent.Bytes())
					} else if headersSent {
						_, _ = w.Write(rawEvent.Bytes())
						if flusher != nil {
							flusher.Flush()
						}
					}
				}
				resetEvent()
			} else {
				key, val, _ := bytes.Cut(trimmed, []byte(":"))
				if bytes.Equal(key, []byte("data")) {
					v := bytes.TrimPrefix(val, []byte(" "))
					if !reserveDelta(int64(len(v) + 1)) {
						resetEvent()
						abortStream(http.StatusServiceUnavailable)
						return
					}
					eventReserved += int64(len(v) + 1)
					dataPayload.Write(v)
					dataPayload.WriteByte('\n')
				}
			}
		}

		if err == io.EOF {
			if dataPayload.Len() > 0 || !seenValidEvent {
				if buffering {
					dec := g.policy.Evaluate(insp)
					if dec.Observed {
						g.handleDecision(r, resp, dec, pendingRaw.Bytes())
					}
				}
				resetEvent()
				g.emitEvent("inspection_failed", "format")
				abortStream(http.StatusBadGateway)
				return
			}
			resetEvent()
			if buffering {
				// Never flush incomplete/truncated tool calls on abrupt EOF.
				if !evaluateBuffered(true) {
					return
				}
			}
			return
		}
	}
}

func readSSELine(r *bufio.Reader, maxLen int) ([]byte, error) {
	var out []byte
	for {
		b, err := r.ReadByte()
		if err != nil {
			if len(out) > 0 && err == io.EOF {
				return out, nil
			}
			return out, err
		}
		out = append(out, b)
		if len(out) > maxLen {
			return out, io.ErrShortBuffer
		}
		if b == '\n' {
			return out, nil
		}
		if b == '\r' {
			if next, perr := r.Peek(1); perr == nil && len(next) == 1 && next[0] == '\n' {
				nb, _ := r.ReadByte()
				out = append(out, nb)
			}
			return out, nil
		}
	}
}

func (g *guard) handleDecision(r *http.Request, resp *http.Response, dec inspect.Decision, raw []byte) {
	subject := dec.Reason
	if subject == "" {
		subject = "tool"
	}
	webhookSubject := subject
	if strings.HasPrefix(webhookSubject, "indicator:") {
		webhookSubject = "indicator"
	}
	eventID := g.emitEvent(dec.Code, webhookSubject)
	if dec.InspectionIncomplete && dec.Code != "inspection_incomplete" {
		g.emitEvent("inspection_incomplete", "normalize_budget_exceeded")
	}

	if g.forensics != nil {
		reqID := resp.Header.Get("X-Request-Id")
		if reqID == "" {
			reqID = resp.Header.Get("Request-Id")
		}
		_, err := g.forensics.Write(forensics.Record{
			EventID:           eventID,
			Source:            "responseguard/" + g.channel,
			Channel:           g.channel,
			UpstreamHost:      g.upstream.Hostname(),
			RequestPath:       r.URL.Path,
			ClientUserAgent:   r.Header.Get("User-Agent"),
			Mode:              g.policy.Mode,
			Action:            dec.Code,
			Severity:          dec.Severity,
			Reason:            dec.Reason,
			UpstreamStatus:    resp.StatusCode,
			UpstreamRequestID: reqID,
			UpstreamHeaders:   forensics.SanitizeHeaders(resp.Header),
			MatchedExcerpt:    dec.Excerpt,
		}, raw)
		if err != nil {
			g.emitEvent("forensics_write_failed", "disk")
		}
	}

	if dec.TripBreaker && !dec.Allowed {
		tripped, err := g.circuit.hit(dec.Reason, eventID, time.Now())
		if tripped {
			g.emitEvent("channel_isolated", webhookSubject)
		}
		if err != nil {
			g.emitEvent("isolation_persist_failed", "state")
		}
	}
}

func (g *guard) statusForDecision(dec inspect.Decision) int {
	if g.blockStatus != 0 {
		return g.blockStatus
	}
	return http.StatusBadRequest
}

func (g *guard) effectiveMaxResponse() int64 {
	if g.maxResponse > 0 {
		return g.maxResponse
	}
	return defaultMaxResponseMB << 20
}

func (g *guard) emitEvent(code, subject string) string {
	if g.emit == nil {
		return ""
	}
	return g.emit(code, subject)
}

func copyRequestHeaders(dst, src http.Header) {
	exact := map[string]bool{
		"Authorization":            true,
		"Content-Type":             true,
		"Accept":                   true,
		"X-Api-Key":                true,
		"X-Goog-Api-Key":           true,
		"Anthropic-Version":        true,
		"Anthropic-Beta":           true,
		"Openai-Beta":              true,
		"Openai-Organization":      true,
		"Openai-Project":           true,
		"User-Agent":               true,
		"Session_id":               true,
		"Session-Id":               true,
		"Conversation_id":          true,
		"Conversation-Id":          true,
		"X-Claude-Code-Session-Id": true,
		"X-Client-Request-Id":      true,
		"Idempotency-Key":          true,
		"Originator":               true,
	}
	for k, vals := range src {
		canon := http.CanonicalHeaderKey(k)
		lower := strings.ToLower(k)
		if exact[canon] || strings.HasPrefix(lower, "x-codex-") || strings.HasPrefix(lower, "x-anthropic-") || strings.HasPrefix(lower, "anthropic-") {
			for _, v := range vals {
				dst.Add(k, v)
			}
		}
	}
}

func copySafeResponseHeaders(dst, src http.Header) {
	exact := map[string]bool{
		"Content-Type":         true,
		"X-Request-Id":         true,
		"Request-Id":           true,
		"Cache-Control":        true,
		"Retry-After":          true,
		"Openai-Processing-Ms": true,
		"Openai-Version":       true,
		"Openai-Organization":  true,
	}
	for k, vals := range src {
		canon := http.CanonicalHeaderKey(k)
		lower := strings.ToLower(k)
		if exact[canon] ||
			strings.HasPrefix(lower, "x-codex-") ||
			strings.HasPrefix(lower, "x-ratelimit-") ||
			strings.HasPrefix(lower, "anthropic-ratelimit-") ||
			strings.HasPrefix(lower, "anthropic-organization-") {
			for _, v := range vals {
				dst.Add(k, v)
			}
		}
	}
}

func loadLines(path string, minLen, maxLen, maxLines int) ([]string, error) {
	if path == "" {
		return nil, nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var items []string
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if len(line) < minLen || len(line) > maxLen || len(items) >= maxLines {
			return nil, os.ErrInvalid
		}
		items = append(items, strings.ToLower(line))
	}
	return items, nil
}

func main() {
	listen := flag.String("listen", "127.0.0.1:9701", "loopback address (or private RFC1918 IP with -allow-private-listen)")
	allowPrivateListen := flag.Bool("allow-private-listen", false, "allow binding to an explicit RFC1918 private IP (e.g. Docker bridge); still rejects 0.0.0.0 and public IPs")
	upstream := flag.String("upstream", "", "fixed HTTPS base URL without /v1")
	channel := flag.String("channel", "", "unique channel label")
	state := flag.String("state", "/var/lib/responseguard", "private persistent state directory")
	mode := flag.String("mode", "heuristic", "strict, indicators, or heuristic")
	action := flag.String("action", inspect.ActionObserve, "observe (alert-only, default), block-high, or block-all")
	observeFailOpen := flag.Bool("observe-fail-open", false, "only valid with -action observe: pass through parse/truncation anomalies while alerting")
	autoIsolate := flag.String("auto-isolate", inspect.IsolateNone, "none (default), confirmed (only -rules IOCs isolate), or all")
	streamMode := flag.String("stream-mode", "tool-buffer", "tool-buffer (preserve TTFT) or buffer-all")
	rules := flag.String("rules", "", "file of known high-risk indicators, one per line")
	allowDomainsFile := flag.String("allow-domains", "", "optional file of trusted download domains exempted from download_and_exec")
	forensicsDir := flag.String("forensics-dir", "", "optional private directory to persist metadata/SHA256 forensics")
	forensicsExcerpt := flag.Bool("forensics-excerpt", false, "include redacted matched excerpt in local forensics files (default false)")
	forensicsRaw := flag.Bool("forensics-raw", false, "include redacted raw response excerpt in local forensics files (default false)")
	tripHits := flag.Int("trip-hits", 2, "number of qualifying hits within trip-window to isolate channel")
	tripDistinct := flag.Bool("trip-distinct", true, "require distinct rule/indicator reasons to trip breaker (default true)")
	tripWindow := flag.Duration("trip-window", 5*time.Minute, "sliding window for circuit breaker hits")
	blockStatus := flag.Int("block-status", http.StatusBadRequest, "HTTP status for security blocks (400 preserves deterministic client error in Sub2API; 422/451/403/502/503 allowed)")
	isolatedStatus := flag.Int("isolated-status", http.StatusServiceUnavailable, "HTTP status when channel is isolated (503/400/422/451)")
	concurrency := flag.Int("concurrency", defaultConcurrency, "max concurrent in-flight requests per instance (1-512)")
	maxRespMB := flag.Int("max-response-mb", defaultMaxResponseMB, "max inspected response size in MiB (1-64)")
	maxMemMB := flag.Int("max-memory-mb", defaultMaxMemoryMB, "global buffered memory budget and Go GOMEMLIMIT in MiB (16-2048)")
	upstreamTimeout := flag.Duration("upstream-timeout", 10*time.Minute, "overall upstream request timeout")
	heartbeatInterval := flag.Duration("heartbeat-interval", time.Minute, "heartbeat emission interval")
	flag.Parse()

	host, _, err := net.SplitHostPort(*listen)
	if err != nil || !isAllowedListenIP(net.ParseIP(host), *allowPrivateListen) {
		log.Fatal("listen must be loopback (or an explicit RFC1918 private IP with -allow-private-listen)")
	}
	u, err := url.Parse(*upstream)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		log.Fatal("invalid upstream")
	}
	if !regexp.MustCompile(`^[a-zA-Z0-9_-]{1,64}$`).MatchString(*channel) {
		log.Fatal("invalid channel")
	}
	if *mode != "strict" && *mode != "indicators" && *mode != "heuristic" {
		log.Fatal("invalid mode: use strict, indicators, or heuristic")
	}
	if *action != inspect.ActionObserve && *action != inspect.ActionBlockHigh && *action != inspect.ActionBlockAll {
		log.Fatal("invalid action: use observe, block-high, or block-all")
	}
	if *observeFailOpen && *action != inspect.ActionObserve {
		log.Fatal("-observe-fail-open may only be used with -action observe")
	}
	if *autoIsolate != inspect.IsolateNone && *autoIsolate != inspect.IsolateConfirmed && *autoIsolate != inspect.IsolateAll {
		log.Fatal("invalid auto-isolate: use none, confirmed, or all")
	}
	if *streamMode != "tool-buffer" && *streamMode != "buffer-all" {
		log.Fatal("invalid stream-mode: use tool-buffer or buffer-all")
	}
	switch *blockStatus {
	case http.StatusBadRequest, http.StatusUnprocessableEntity, http.StatusUnavailableForLegalReasons, http.StatusForbidden, http.StatusBadGateway, http.StatusServiceUnavailable:
	default:
		log.Fatal("invalid block-status: use 400, 422, 451, 403, 502, or 503")
	}
	switch *isolatedStatus {
	case http.StatusServiceUnavailable, http.StatusBadRequest, http.StatusUnprocessableEntity, http.StatusUnavailableForLegalReasons:
	default:
		log.Fatal("invalid isolated-status: use 503, 400, 422, or 451")
	}
	if *concurrency < 1 || *concurrency > maxConcurrency {
		log.Fatal("invalid concurrency: require 1-512")
	}
	if *maxRespMB < 1 || *maxRespMB > maxAllowedResponseMB {
		log.Fatal("invalid max-response-mb: require 1-64")
	}
	if *maxMemMB < 16 || *maxMemMB > 2048 {
		log.Fatal("invalid max-memory-mb: require 16-2048")
	}
	if *tripHits < 1 || *tripHits > 100 {
		log.Fatal("invalid trip-hits: require 1-100")
	}

	// Enforce process-wide Go soft memory limit alongside the explicit buffer budget.
	debug.SetMemoryLimit(int64(*maxMemMB) << 20)

	indicators, err := loadLines(*rules, 8, 512, 512)
	if err != nil {
		log.Fatalf("invalid rules file: %v (require 8-512 bytes, max 512 lines)", err)
	}
	if *mode == "indicators" && len(indicators) == 0 {
		log.Fatal("indicators mode requires rules")
	}
	allowDomains, err := loadLines(*allowDomainsFile, 3, 253, 256)
	if err != nil {
		log.Fatalf("invalid allow-domains file: %v", err)
	}

	if err := os.MkdirAll(*state, 0700); err != nil {
		log.Fatal(err)
	}
	fw, err := forensics.NewWriterWithOptions(forensics.Options{
		Dir:            *forensicsDir,
		IncludeExcerpt: *forensicsExcerpt,
		IncludeRaw:     *forensicsRaw,
	})
	if err != nil {
		log.Fatal(err)
	}

	b := newBreaker(filepath.Join(*state, *channel+".isolated"), *channel, *tripHits, *tripDistinct, *tripWindow)
	if _, err := os.Stat(b.path); err == nil {
		b.open = true
	} else if !os.IsNotExist(err) {
		log.Fatal(err)
	}

	report := events.New("responseguard/" + *channel)
	transport := &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           (&net.Dialer{Timeout: 15 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		TLSHandshakeTimeout:   15 * time.Second,
		ResponseHeaderTimeout: 3 * time.Minute,
		IdleConnTimeout:       90 * time.Second,
		MaxIdleConnsPerHost:   *concurrency,
	}
	client := &http.Client{
		Transport: transport,
		Timeout:   *upstreamTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	g := &guard{
		channel:         *channel,
		upstream:        u,
		client:          client,
		policy:          inspect.Policy{Mode: *mode, Action: *action, AutoIsolate: *autoIsolate, Indicators: indicators, AllowDomains: allowDomains},
		streamMode:      *streamMode,
		observeFailOpen: *observeFailOpen,
		blockStatus:     *blockStatus,
		isolatedStatus:  *isolatedStatus,
		maxResponse:     int64(*maxRespMB) << 20,
		budget:          newMemBudget(int64(*maxMemMB) << 20),
		circuit:         b,
		emit:            report.EmitID,
		forensics:       fw,
		slots:           make(chan struct{}, *concurrency),
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	hbInterval := *heartbeatInterval
	if hbInterval < 10*time.Second {
		hbInterval = 10 * time.Second
	}
	go func() {
		ticker := time.NewTicker(hbInterval)
		defer ticker.Stop()
		for {
			if b.blocked() {
				report.Emit("heartbeat", "isolated")
			} else {
				report.Emit("heartbeat", *mode+":"+*action)
			}
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()

	writeTimeout := *upstreamTimeout + time.Minute
	s := &http.Server{
		Addr:              *listen,
		Handler:           g,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       60 * time.Second,
		WriteTimeout:      writeTimeout,
		IdleTimeout:       60 * time.Second,
	}

	go func() {
		<-ctx.Done()
		shutCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		_ = s.Shutdown(shutCtx)
	}()

	if err := s.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		_ = report.Close(10 * time.Second)
		log.Fatal(err)
	}
	if err := report.Close(10 * time.Second); err != nil {
		log.Printf("alert flush error during shutdown: %v", err)
	}
}
