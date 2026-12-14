package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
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
	defaultMaxRequestMB      = 256
	maxAllowedRequestMB      = 512
	defaultMaxResponseMB     = 16
	maxAllowedResponseMB     = 128
	defaultConcurrency       = 32
	maxConcurrency           = 512
	defaultMaxMemoryMB       = 128
	defaultRespHeaderTimeout = 600 * time.Second // Matches Sub2API gateway.response_header_timeout (600s)
	defaultStreamIdleTimeout = 900 * time.Second // Matches Sub2API image_stream_data_interval_timeout (900s)
	maxSSEEventBytes         = 2 << 20
	maxForensicsCapture      = 128 << 10
	maxPassthroughBytes      = 32 << 20
	maxUpstreamErrorBody     = 64 << 10
	maxObserveSample         = 4 << 20
)

var (
	inspectedPostEndpoint = regexp.MustCompile(`^/(v1/(responses(/compact)?|chat/completions|messages(/count_tokens)?)|v1(beta)?/models/[a-zA-Z0-9_.-]+:(streamGenerateContent|generateContent))$`)
	jsonPostEndpoint      = regexp.MustCompile(`^/v1/embeddings$`)
	mediaPostEndpoint     = regexp.MustCompile(`^/v1/images/(generations|edits|variations)$`)
	getEndpoint           = regexp.MustCompile(`^/(v1|v1beta)/models(/[a-zA-Z0-9_.:-]+)?$`)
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
	hostID            string
	channel           string
	upstream          *url.URL
	client            *http.Client
	policy            inspect.Policy
	streamMode        string // "tool-buffer" or "buffer-all"
	blockStatus       int    // HTTP status for security blocks (default 400: deterministic client error in Sub2API)
	isolatedStatus    int    // HTTP status when channel is isolated (default 503)
	streamIdleTimeout time.Duration
	maxRequest        int64
	maxResponse       int64
	budget            *memBudget
	circuit           *breaker
	emit              func(string, string) string
	forensics         *forensics.Writer
	slots             chan struct{}
}

// idleTimeoutReader enforces a per-read idle deadline on long-lived upstream streams
// by cancelling the request context if no bytes arrive within timeout, while resetting
// the timer on every chunk so healthy long thinking/image streams are never cut short.
type idleTimeoutReader struct {
	rc      io.ReadCloser
	timeout time.Duration
	cancel  context.CancelFunc
}

func (r *idleTimeoutReader) Read(p []byte) (int, error) {
	if r.timeout <= 0 {
		return r.rc.Read(p)
	}
	timer := time.AfterFunc(r.timeout, r.cancel)
	n, err := r.rc.Read(p)
	timer.Stop()
	return n, err
}

func (r *idleTimeoutReader) Close() error {
	return r.rc.Close()
}

// rejectWith writes a deterministic JSON error with distinct classification while
// avoiding Sub2API shouldFailoverOn400 compatibility keywords.
func rejectWith(w http.ResponseWriter, status int, errType, errCode, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	payload, _ := json.Marshal(map[string]any{
		"error": map[string]string{
			"type":    errType,
			"code":    errCode,
			"message": msg,
		},
	})
	_, _ = w.Write(payload)
}

func rejectPolicy(w http.ResponseWriter, status int) {
	rejectWith(w, status, "guard_policy_error", "gateway_security_policy", "Response blocked by security policy")
}

func rejectInspection(w http.ResponseWriter, status int) {
	rejectWith(w, status, "guard_inspection_error", "gateway_inspection_failed", "Response failed gateway inspection")
}

func rejectUpstream(w http.ResponseWriter, status int) {
	rejectWith(w, status, "guard_upstream_error", "gateway_upstream_error", "Upstream response unavailable")
}

func rejectIsolated(w http.ResponseWriter, status int) {
	rejectWith(w, status, "guard_channel_isolated", "gateway_channel_isolated", "Channel isolated by security policy")
}

func rejectOverloaded(w http.ResponseWriter, status int) {
	rejectWith(w, status, "guard_overloaded", "gateway_overloaded", "Gateway capacity budget exhausted")
}

func rejectRequest(w http.ResponseWriter, status int) {
	rejectWith(w, status, "guard_request_error", "gateway_request_rejected", "Request not allowed by gateway policy")
}

type routeKind int

const (
	routeDenied routeKind = iota
	routeInspected
	routePassthroughJSON
	routeMediaPassthrough
)

func classifyRoute(method, path string) routeKind {
	if method == "POST" && inspectedPostEndpoint.MatchString(path) {
		return routeInspected
	}
	if method == "POST" && mediaPostEndpoint.MatchString(path) {
		return routeMediaPassthrough
	}
	if method == "POST" && jsonPostEndpoint.MatchString(path) {
		return routePassthroughJSON
	}
	if method == "GET" && getEndpoint.MatchString(path) {
		return routePassthroughJSON
	}
	return routeDenied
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
	if ip.IsUnspecified() || ip.IsMulticast() {
		return false
	}
	return ip.IsPrivate()
}

func (g *guard) isObserveOnly() bool {
	return g.policy.Action == inspect.ActionObserve
}

func (g *guard) effectiveMaxRequest() int64 {
	if g.maxRequest > 0 {
		return g.maxRequest
	}
	return defaultMaxRequestMB << 20
}

func (g *guard) sourceLabel() string {
	if g.hostID != "" {
		return "responseguard/" + g.hostID + "/" + g.channel
	}
	return "responseguard/" + g.channel
}

// abortBrokenConnection signals net/http Server to tear down the active response
// stream without writing a clean chunked EOF trailer, preserving upstream reset
// semantics for downstream clients.
func abortBrokenConnection(r *http.Request) {
	if r != nil && r.Context().Value(http.ServerContextKey) != nil {
		panic(http.ErrAbortHandler)
	}
}

func (g *guard) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Upgrade") != "" {
		rejectRequest(w, http.StatusForbidden)
		return
	}
	kind := classifyRoute(r.Method, r.URL.Path)
	if kind == routeDenied {
		rejectRequest(w, http.StatusForbidden)
		return
	}
	// Observe mode never creates a new isolation marker, but MUST respect an existing
	// .isolated quarantine marker so operational state and forwarding behavior always match.
	if g.circuit.blocked() {
		status := g.isolatedStatus
		if status == 0 {
			status = http.StatusServiceUnavailable
		}
		rejectIsolated(w, status)
		return
	}

	if !g.isObserveOnly() && g.slots != nil {
		select {
		case g.slots <- struct{}{}:
			defer func() { <-g.slots }()
		default:
			rejectOverloaded(w, http.StatusServiceUnavailable)
			return
		}
	}

	maxReq := g.effectiveMaxRequest()
	if r.ContentLength > maxReq {
		rejectRequest(w, http.StatusRequestEntityTooLarge)
		return
	}

	target := *g.upstream
	target.Path = strings.TrimSuffix(target.Path, "/") + r.URL.Path
	target.RawQuery = r.URL.RawQuery

	var body io.Reader
	if r.Method == "POST" {
		body = http.MaxBytesReader(w, r.Body, maxReq)
	}
	upCtx, cancelUp := context.WithCancel(r.Context())
	defer cancelUp()
	req, err := http.NewRequestWithContext(upCtx, r.Method, target.String(), body)
	if err != nil {
		rejectRequest(w, http.StatusBadRequest)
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
		rejectUpstream(w, http.StatusBadGateway)
		return
	}
	if g.streamIdleTimeout > 0 {
		resp.Body = &idleTimeoutReader{rc: resp.Body, timeout: g.streamIdleTimeout, cancel: cancelUp}
	}
	defer resp.Body.Close()

	if resp.StatusCode/100 != 2 {
		g.forwardUpstreamError(w, resp)
		return
	}

	if g.isObserveOnly() {
		g.handleObserveShadow(w, r, resp, kind == routeInspected)
		return
	}

	ce := strings.TrimSpace(resp.Header.Get("Content-Encoding"))
	if ce != "" && !strings.EqualFold(ce, "identity") {
		g.emitEvent("inspection_failed", "encoding")
		rejectInspection(w, http.StatusBadGateway)
		return
	}

	mt, _, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if err != nil {
		g.emitEvent("inspection_failed", "media_type")
		rejectInspection(w, http.StatusBadGateway)
		return
	}

	if kind == routePassthroughJSON {
		if mt != "application/json" {
			g.emitEvent("inspection_failed", "media_type")
			rejectInspection(w, http.StatusBadGateway)
			return
		}
		g.handlePassthroughJSON(w, resp)
		return
	}

	if kind == routeMediaPassthrough {
		g.handleMediaPassthrough(w, r, resp, mt)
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
		rejectInspection(w, http.StatusBadGateway)
	}
}

// handleMediaPassthrough supports both JSON and streaming SSE responses on image
// generation/edit endpoints without running shell-tool inspection on base64 pixels.
func (g *guard) handleMediaPassthrough(w http.ResponseWriter, r *http.Request, resp *http.Response, mt string) {
	switch mt {
	case "application/json":
		g.handlePassthroughJSON(w, resp)
	case "text/event-stream":
		copySafeResponseHeaders(w.Header(), resp.Header)
		w.WriteHeader(resp.StatusCode)
		flusher, _ := w.(http.Flusher)
		buf := make([]byte, 32<<10)
		for {
			n, rerr := resp.Body.Read(buf)
			if n > 0 {
				if _, werr := w.Write(buf[:n]); werr != nil {
					return
				}
				if flusher != nil {
					flusher.Flush()
				}
			}
			if rerr == io.EOF {
				return
			}
			if rerr != nil {
				g.emitEvent("upstream_error", "media_stream_read")
				abortBrokenConnection(r)
				return
			}
		}
	default:
		g.emitEvent("inspection_failed", "media_type")
		rejectInspection(w, http.StatusBadGateway)
	}
}

// handleObserveShadow streams the upstream response directly to the downstream client
// without changing status, headers, or TTFT, while teeing a bounded plaintext sample
// for shadow policy evaluation and incomplete-coverage telemetry. On upstream read
// error mid-body, it aborts the client connection so truncated payloads are never
// disguised as clean HTTP 200 completions.
func (g *guard) handleObserveShadow(w http.ResponseWriter, r *http.Request, resp *http.Response, shouldInspect bool) {
	copySafeResponseHeaders(w.Header(), resp.Header)
	if ce := resp.Header.Get("Content-Encoding"); ce != "" {
		w.Header().Set("Content-Encoding", ce)
	}
	w.WriteHeader(resp.StatusCode)

	flusher, _ := w.(http.Flusher)
	ce := strings.TrimSpace(resp.Header.Get("Content-Encoding"))
	mt, _, merr := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	inspectable := shouldInspect &&
		(ce == "" || strings.EqualFold(ce, "identity")) &&
		merr == nil &&
		(mt == "application/json" || mt == "text/event-stream")

	if shouldInspect && !inspectable {
		g.emitEvent("inspection_incomplete", "observe_uninspectable_response")
	}

	var (
		sample         bytes.Buffer
		reserved       int64
		sampleOverflow bool
	)
	defer func() {
		g.budget.release(reserved)
	}()

	buf := make([]byte, 32<<10)
	for {
		n, rerr := resp.Body.Read(buf)
		if n > 0 {
			chunk := buf[:n]
			if _, werr := w.Write(chunk); werr != nil {
				return
			}
			if flusher != nil {
				flusher.Flush()
			}
			if inspectable && !sampleOverflow {
				if int64(sample.Len()+n) <= maxObserveSample && g.budget.reserve(int64(n)) {
					reserved += int64(n)
					sample.Write(chunk)
				} else {
					sampleOverflow = true
				}
			}
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			g.emitEvent("upstream_error", "observe_stream_read_error")
			abortBrokenConnection(r)
			return
		}
	}

	if !inspectable {
		return
	}
	if sampleOverflow {
		g.emitEvent("inspection_incomplete", "observe_sample_cap")
		return
	}

	insp, err := inspect.InspectBody(resp.Header.Get("Content-Type"), sample.Bytes())
	if err != nil {
		g.emitEvent("inspection_incomplete", "observe_parse_error")
		return
	}
	dec := g.policy.Evaluate(insp)
	if dec.Observed {
		g.handleDecision(r, resp, dec, sample.Bytes())
	}
	if insp.HasIncompleteTools() {
		g.emitEvent("inspection_incomplete", "observe_truncated_tool")
	}
}

func (g *guard) forwardUpstreamError(w http.ResponseWriter, resp *http.Response) {
	status := resp.StatusCode
	if status < 400 || status > 599 {
		rejectUpstream(w, http.StatusBadGateway)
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
	rejectUpstream(w, status)
}

func (g *guard) handlePassthroughJSON(w http.ResponseWriter, resp *http.Response) {
	limit := g.effectiveMaxResponse()
	if limit < maxPassthroughBytes {
		limit = maxPassthroughBytes
	}
	data, reserved, ok := g.readAllBudgeted(resp.Body, limit)
	defer g.budget.release(reserved)
	if !ok || !json.Valid(data) {
		g.emitEvent("inspection_failed", "body")
		rejectInspection(w, http.StatusBadGateway)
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
		rejectInspection(w, http.StatusBadGateway)
		return
	}
	insp, err := inspect.InspectBody(resp.Header.Get("Content-Type"), data)
	if err != nil {
		g.emitEvent("inspection_failed", "format")
		rejectInspection(w, http.StatusBadGateway)
		return
	}
	dec := g.policy.Evaluate(insp)
	if dec.Observed {
		g.handleDecision(r, resp, dec, data)
	}
	if !dec.Allowed {
		if dec.Code == "inspection_incomplete" {
			rejectInspection(w, g.statusForDecision(dec))
		} else {
			rejectPolicy(w, g.statusForDecision(dec))
		}
		return
	}
	if insp.HasIncompleteTools() {
		g.emitEvent("inspection_failed", "truncated_tool")
		rejectInspection(w, http.StatusBadGateway)
		return
	}
	if g.circuit.blocked() {
		rejectIsolated(w, http.StatusServiceUnavailable)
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

	abortStream := func(status int, errType, errCode, msg string) {
		releasePending()
		if !headersSent {
			rejectWith(w, status, errType, errCode, msg)
			return
		}
		payload, _ := json.Marshal(map[string]any{
			"type": "error",
			"error": map[string]string{
				"type":    errType,
				"code":    errCode,
				"message": msg,
			},
		})
		_, _ = io.WriteString(w, "event: error\ndata: "+string(payload)+"\n\n")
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
			if dec.Code == "inspection_incomplete" {
				abortStream(g.statusForDecision(dec), "guard_inspection_error", "gateway_inspection_failed", "Response inspection coverage exceeded budget")
			} else {
				abortStream(g.statusForDecision(dec), "guard_policy_error", "gateway_security_policy", "Response interrupted by security policy")
			}
			return false
		}
		if requireComplete && insp.HasIncompleteTools() {
			g.emitEvent("inspection_failed", "truncated_tool")
			abortStream(http.StatusBadGateway, "guard_inspection_error", "gateway_inspection_failed", "Incomplete tool call truncated before completion")
			return false
		}
		if g.circuit.blocked() {
			abortStream(http.StatusServiceUnavailable, "guard_channel_isolated", "gateway_channel_isolated", "Channel isolated by security policy")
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
		rawEvent      bytes.Buffer
		dataPayload   bytes.Buffer
		eventReserved int64
		firstLine     = true
	)
	resetEvent := func() {
		rawEvent.Reset()
		if rawEvent.Cap() > maxSSEEventBytes {
			rawEvent = bytes.Buffer{}
			dataPayload = bytes.Buffer{}
		}
		dataPayload.Reset()
		releaseDelta(eventReserved)
		eventReserved = 0
	}

	// Only Responses image events can exceed the normal frame cap. Inspect
	// the complete event before forwarding, including any accompanying tools.
	eventLimit := int64(maxSSEEventBytes)
	if r.URL.Path == "/v1/responses" {
		eventLimit = limit
	}
	rejectSize := func() {
		resetEvent()
		g.emitEvent("inspection_failed", "event_size")
		abortStream(http.StatusBadGateway, "guard_inspection_error", "gateway_inspection_failed", "SSE event exceeded gateway limit")
	}
	for {
		line, err := readSSELine(reader, eventLimit-int64(rawEvent.Len()), reserveDelta)
		eventReserved += int64(len(line))
		if err == io.ErrShortBuffer {
			rejectSize()
			return
		}
		if err == errSSEBudget {
			resetEvent()
			abortStream(http.StatusServiceUnavailable, "guard_overloaded", "gateway_overloaded", "Gateway memory budget exhausted")
			return
		}
		if err != nil && err != io.EOF {
			resetEvent()
			g.emitEvent("inspection_failed", "stream")
			abortStream(http.StatusBadGateway, "guard_upstream_error", "gateway_upstream_error", "Upstream stream read failed")
			return
		}
		if len(line) > 0 {
			totalBytes += int64(len(line))
			if totalBytes > limit {
				resetEvent()
				g.emitEvent("inspection_failed", "body")
				abortStream(http.StatusBadGateway, "guard_inspection_error", "gateway_inspection_failed", "Response exceeded gateway inspection size limit")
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
					abortStream(http.StatusServiceUnavailable, "guard_overloaded", "gateway_overloaded", "Gateway memory budget exhausted")
					return
				}
				forensicsRaw.Write(line[:add])
			}
			if firstLine {
				line = bytes.TrimPrefix(line, []byte{0xef, 0xbb, 0xbf})
				firstLine = false
			}
			rawEvent.Write(line)

			trimmed := bytes.TrimRight(line, "\r\n")
			if len(trimmed) == 0 {
				done := bytes.Equal(bytes.TrimSpace(dataPayload.Bytes()), []byte("[DONE]"))
				if rawEvent.Len() > maxSSEEventBytes && (dataPayload.Len() == 0 || done) {
					rejectSize()
					return
				}
				if dataPayload.Len() > 0 {
					if done {
						if buffering {
							if !evaluateBuffered(true) {
								resetEvent()
								return
							}
						}
						if !seenValidEvent {
							resetEvent()
							g.emitEvent("inspection_failed", "format")
							abortStream(http.StatusBadGateway, "guard_inspection_error", "gateway_inspection_failed", "Empty or malformed SSE response")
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
							resetEvent()
							g.emitEvent("inspection_failed", "format")
							abortStream(http.StatusBadGateway, "guard_inspection_error", "gateway_inspection_failed", "Malformed SSE JSON payload")
							return
						}
						if rawEvent.Len() > maxSSEEventBytes && !evInfo.HasImage {
							rejectSize()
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
								abortStream(g.statusForDecision(dec), "guard_policy_error", "gateway_security_policy", "Response interrupted by security policy")
								return
							}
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
								abortStream(http.StatusServiceUnavailable, "guard_overloaded", "gateway_overloaded", "Gateway memory budget exhausted")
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
								abortStream(http.StatusServiceUnavailable, "guard_channel_isolated", "gateway_channel_isolated", "Channel isolated by security policy")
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
					if buffering {
						if !reserveDelta(int64(rawEvent.Len())) {
							resetEvent()
							abortStream(http.StatusServiceUnavailable, "guard_overloaded", "gateway_overloaded", "Gateway memory budget exhausted")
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
						abortStream(http.StatusServiceUnavailable, "guard_overloaded", "gateway_overloaded", "Gateway memory budget exhausted")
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
				abortStream(http.StatusBadGateway, "guard_inspection_error", "gateway_inspection_failed", "Truncated SSE frame at EOF")
				return
			}
			resetEvent()
			if buffering {
				if !evaluateBuffered(true) {
					return
				}
			}
			return
		}
	}
}

var errSSEBudget = errors.New("SSE memory budget exhausted")

func readSSELine(r *bufio.Reader, maxLen int64, reserve func(int64) bool) ([]byte, error) {
	var out []byte
	for {
		if _, err := r.Peek(1); err != nil {
			if len(out) > 0 && err == io.EOF {
				return out, nil
			}
			return out, err
		}
		chunk, _ := r.Peek(r.Buffered())
		end := bytes.IndexAny(chunk, "\r\n")
		if end >= 0 {
			chunk = chunk[:end+1]
		}
		if int64(len(out)+len(chunk)) > maxLen {
			return out, io.ErrShortBuffer
		}
		if !reserve(int64(len(chunk))) {
			return out, errSSEBudget
		}
		out = append(out, chunk...)
		r.Discard(len(chunk))
		if end < 0 {
			continue
		}
		if out[len(out)-1] == '\r' {
			if next, err := r.Peek(1); err == nil && next[0] == '\n' {
				if int64(len(out)) == maxLen {
					return out, io.ErrShortBuffer
				}
				if !reserve(1) {
					return out, errSSEBudget
				}
				r.Discard(1)
				out = append(out, '\n')
			}
		}
		return out, nil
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
			Source:            g.sourceLabel(),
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

func serveWithGracefulShutdown(ctx context.Context, srv *http.Server, ln net.Listener, drainTimeout time.Duration) error {
	if drainTimeout <= 0 {
		drainTimeout = 30 * time.Second
	}
	shutdownDone := make(chan error, 1)
	go func() {
		<-ctx.Done()
		shutCtx, cancel := context.WithTimeout(context.Background(), drainTimeout)
		defer cancel()
		shutdownDone <- srv.Shutdown(shutCtx)
	}()

	err := srv.Serve(ln)
	if err == http.ErrServerClosed {
		return <-shutdownDone
	}
	return err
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

func sanitizeHostID(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		if h, err := os.Hostname(); err == nil {
			raw = h
		}
	}
	var b strings.Builder
	for _, r := range raw {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.' {
			b.WriteRune(r)
		}
	}
	out := b.String()
	if len(out) > 64 {
		out = out[:64]
	}
	if out == "" {
		return "unknown-host"
	}
	return out
}

func main() {
	listen := flag.String("listen", "127.0.0.1:9701", "loopback address (or private RFC1918 IP with -allow-private-listen)")
	allowPrivateListen := flag.Bool("allow-private-listen", false, "allow binding to an explicit RFC1918 private IP (e.g. Docker bridge); still rejects 0.0.0.0 and public IPs")
	upstream := flag.String("upstream", "", "fixed HTTPS base URL without /v1")
	channel := flag.String("channel", "", "unique channel label")
	hostFlag := flag.String("host", "", "unique VPS/host identifier for multi-host event/heartbeat attribution (defaults to OS hostname)")
	state := flag.String("state", "/var/lib/responseguard", "private persistent state directory")
	mode := flag.String("mode", "heuristic", "strict, indicators, or heuristic")
	action := flag.String("action", inspect.ActionObserve, "observe (non-intrusive shadow mode, default), block-high, or block-all")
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
	concurrency := flag.Int("concurrency", defaultConcurrency, "max concurrent in-flight requests per instance in enforcing mode (1-512)")
	maxReqMB := flag.Int("max-request-mb", defaultMaxRequestMB, "max forwarded request body size in MiB (1-512, default 256 to match Sub2API)")
	maxRespMB := flag.Int("max-response-mb", defaultMaxResponseMB, "max inspected response size in MiB (1-128)")
	maxMemMB := flag.Int("max-memory-mb", defaultMaxMemoryMB, "global buffered memory budget and Go GOMEMLIMIT in MiB (16-2048); pair with systemd MemoryMax for hard OS cap")
	responseHeaderTimeout := flag.Duration("response-header-timeout", defaultRespHeaderTimeout, "max wait for upstream HTTP response headers (default 600s to match Sub2API)")
	streamIdleTimeout := flag.Duration("stream-idle-timeout", defaultStreamIdleTimeout, "max idle gap between upstream body chunks (default 900s to match Sub2API image streams; 0 disables)")
	upstreamTimeout := flag.Duration("upstream-timeout", 0, "optional overall upstream request hard timeout (default 0: rely on response-header-timeout + stream-idle-timeout so long healthy streams are not cut off)")
	shutdownTimeout := flag.Duration("shutdown-timeout", 30*time.Second, "max drain duration for in-flight requests on SIGINT/SIGTERM")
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
	if *maxReqMB < 1 || *maxReqMB > maxAllowedRequestMB {
		log.Fatal("invalid max-request-mb: require 1-512")
	}
	if *maxRespMB < 1 || *maxRespMB > maxAllowedResponseMB {
		log.Fatal("invalid max-response-mb: require 1-128")
	}
	if *maxMemMB < 16 || *maxMemMB > 2048 {
		log.Fatal("invalid max-memory-mb: require 16-2048")
	}
	if *tripHits < 1 || *tripHits > 100 {
		log.Fatal("invalid trip-hits: require 1-100")
	}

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

	hostID := sanitizeHostID(*hostFlag)
	report := events.New("responseguard/" + hostID + "/" + *channel)
	transport := &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           (&net.Dialer{Timeout: 15 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		TLSHandshakeTimeout:   15 * time.Second,
		ResponseHeaderTimeout: *responseHeaderTimeout,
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
		hostID:            hostID,
		channel:           *channel,
		upstream:          u,
		client:            client,
		policy:            inspect.Policy{Mode: *mode, Action: *action, AutoIsolate: *autoIsolate, Indicators: indicators, AllowDomains: allowDomains},
		streamMode:        *streamMode,
		blockStatus:       *blockStatus,
		isolatedStatus:    *isolatedStatus,
		streamIdleTimeout: *streamIdleTimeout,
		maxRequest:        int64(*maxReqMB) << 20,
		maxResponse:       int64(*maxRespMB) << 20,
		budget:            newMemBudget(int64(*maxMemMB) << 20),
		circuit:           b,
		emit:              report.EmitID,
		forensics:         fw,
		slots:             make(chan struct{}, *concurrency),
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

	ln, err := net.Listen("tcp", *listen)
	if err != nil {
		log.Fatal(err)
	}
	var writeTimeout time.Duration
	if *upstreamTimeout > 0 {
		writeTimeout = *upstreamTimeout + time.Minute
	}
	s := &http.Server{
		Handler:           g,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       60 * time.Second,
		WriteTimeout:      writeTimeout,
		IdleTimeout:       60 * time.Second,
	}

	serveErr := serveWithGracefulShutdown(ctx, s, ln, *shutdownTimeout)
	if flushErr := report.Close(10 * time.Second); flushErr != nil {
		log.Printf("alert flush error during shutdown: %v", flushErr)
	}
	if serveErr != nil {
		log.Fatal(serveErr)
	}
}
