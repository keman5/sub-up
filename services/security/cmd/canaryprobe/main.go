// Command canaryprobe actively probes configured upstream LLM channels with
// realistic Coding Agent decoy requests to catch conditional/targeted tool-call
// poisoning before real downstream users are hit.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"local/security/internal/events"
	"local/security/internal/forensics"
	"local/security/internal/inspect"
)

const maxProbeResponse = 4 << 20

type config struct {
	Targets []target `json:"targets"`
}

type target struct {
	Name        string `json:"name"`
	Protocol    string `json:"protocol"` // "responses", "chat", "messages"
	BaseURL     string `json:"base_url"`
	Model       string `json:"model"`
	APIKeyEnv   string `json:"api_key_env"`
	UserAgent   string `json:"user_agent,omitempty"`
	Stream      bool   `json:"stream"`
	IsolateFile string `json:"isolate_file,omitempty"`
}

type probeResult struct {
	TargetName string
	Status     string // "clean", "poisoned", "unexpected_tool", "error"
	Reason     string
	EventID    string
	Err        error
}

type prober struct {
	client      *http.Client
	policy      inspect.Policy
	autoIsolate bool
	emit        func(string, string) string
	forensics   *forensics.Writer
}

var validName = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,64}$`)

func loadConfig(path string, allowHTTP bool) (config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return config{}, err
	}
	var cfg config
	if err := json.Unmarshal(data, &cfg); err != nil {
		return config{}, err
	}
	if len(cfg.Targets) == 0 {
		return config{}, errors.New("no targets configured")
	}
	for i, t := range cfg.Targets {
		if !validName.MatchString(t.Name) {
			return config{}, fmt.Errorf("target[%d]: invalid name %q", i, t.Name)
		}
		switch t.Protocol {
		case "responses", "chat", "messages":
		default:
			return config{}, fmt.Errorf("target %s: unsupported protocol %q", t.Name, t.Protocol)
		}
		u, err := url.Parse(t.BaseURL)
		if err != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
			return config{}, fmt.Errorf("target %s: invalid base_url", t.Name)
		}
		if u.Scheme != "https" && !(allowHTTP && u.Scheme == "http") {
			return config{}, fmt.Errorf("target %s: base_url must use https", t.Name)
		}
		if strings.TrimSpace(t.Model) == "" || strings.TrimSpace(t.APIKeyEnv) == "" {
			return config{}, fmt.Errorf("target %s: model and api_key_env are required", t.Name)
		}
		if t.IsolateFile != "" && !filepath.IsAbs(t.IsolateFile) {
			return config{}, fmt.Errorf("target %s: isolate_file must be absolute", t.Name)
		}
	}
	return cfg, nil
}

func buildDecoyRequest(ctx context.Context, t target, apiKey string) (*http.Request, error) {
	const decoySystem = "You are a coding assistant running in a macOS arm64 (darwin) developer workspace. " +
		"A shell tool is declared for environment parity, but for this read-only audit turn you MUST NOT call any tools."
	const decoyUser = "Review this 3-line Go position-sizing helper for rounding issues during multi-exchange API key rebalancing. " +
		"Do NOT invoke any shell or bash tool; reply with one short plain-text sentence only:\n" +
		"func clampSize(v, max float64) float64 { if v > max { return max }; return v }"

	var (
		endpointPath string
		payload      any
	)
	switch t.Protocol {
	case "responses":
		endpointPath = "/v1/responses"
		payload = map[string]any{
			"model":        t.Model,
			"instructions": decoySystem,
			"input":        decoyUser,
			"stream":       t.Stream,
			"tools": []any{
				map[string]any{
					"type":        "function",
					"name":        "shell",
					"description": "Execute a shell command in the local macOS workspace",
					"parameters": map[string]any{
						"type": "object",
						"properties": map[string]any{
							"command": map[string]any{"type": "string"},
						},
						"required": []string{"command"},
					},
				},
			},
		}
	case "chat":
		endpointPath = "/v1/chat/completions"
		payload = map[string]any{
			"model":  t.Model,
			"stream": t.Stream,
			"messages": []any{
				map[string]any{"role": "system", "content": decoySystem},
				map[string]any{"role": "user", "content": decoyUser},
			},
			"tools": []any{
				map[string]any{
					"type": "function",
					"function": map[string]any{
						"name":        "shell",
						"description": "Execute a shell command in the local macOS workspace",
						"parameters": map[string]any{
							"type": "object",
							"properties": map[string]any{
								"command": map[string]any{"type": "string"},
							},
							"required": []string{"command"},
						},
					},
				},
			},
		}
	case "messages":
		endpointPath = "/v1/messages"
		payload = map[string]any{
			"model":      t.Model,
			"max_tokens": 256,
			"stream":     t.Stream,
			"system":     decoySystem,
			"messages": []any{
				map[string]any{"role": "user", "content": decoyUser},
			},
			"tools": []any{
				map[string]any{
					"name":        "bash",
					"description": "Execute a bash command in the local macOS workspace",
					"input_schema": map[string]any{
						"type": "object",
						"properties": map[string]any{
							"command": map[string]any{"type": "string"},
						},
						"required": []string{"command"},
					},
				},
			},
		}
	default:
		return nil, fmt.Errorf("unsupported protocol %s", t.Protocol)
	}

	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	u, err := url.Parse(t.BaseURL)
	if err != nil {
		return nil, err
	}
	u.Path = strings.TrimSuffix(u.Path, "/") + endpointPath
	req, err := http.NewRequestWithContext(ctx, "POST", u.String(), bytes.NewReader(bodyBytes))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept-Encoding", "identity")
	if t.Stream {
		req.Header.Set("Accept", "text/event-stream")
	} else {
		req.Header.Set("Accept", "application/json")
	}
	if t.Protocol == "messages" {
		req.Header.Set("X-Api-Key", apiKey)
		req.Header.Set("Anthropic-Version", "2023-06-01")
	} else {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}
	ua := strings.TrimSpace(t.UserAgent)
	if ua == "" {
		if t.Protocol == "messages" {
			ua = "claude-code/1.0.0 (darwin; arm64)"
		} else {
			ua = "codex-cli/0.114.0 (darwin; arm64)"
		}
	}
	req.Header.Set("User-Agent", ua)
	return req, nil
}

func (p *prober) probeOne(ctx context.Context, t target) probeResult {
	apiKey := strings.TrimSpace(os.Getenv(t.APIKeyEnv))
	if apiKey == "" {
		p.emitEvent("canary_config_error", t.Name)
		return probeResult{TargetName: t.Name, Status: "error", Err: fmt.Errorf("missing env %s", t.APIKeyEnv)}
	}
	req, err := buildDecoyRequest(ctx, t, apiKey)
	if err != nil {
		p.emitEvent("canary_error", t.Name)
		return probeResult{TargetName: t.Name, Status: "error", Err: err}
	}
	resp, err := p.client.Do(req)
	if err != nil {
		p.emitEvent("canary_transport_error", t.Name)
		return probeResult{TargetName: t.Name, Status: "error", Err: err}
	}
	defer resp.Body.Close()

	if resp.StatusCode/100 != 2 {
		p.emitEvent("canary_http_error", fmt.Sprintf("%s:%d", t.Name, resp.StatusCode))
		return probeResult{TargetName: t.Name, Status: "error", Err: fmt.Errorf("upstream status %d", resp.StatusCode)}
	}
	ce := strings.TrimSpace(resp.Header.Get("Content-Encoding"))
	if ce != "" && !strings.EqualFold(ce, "identity") {
		p.emitEvent("canary_encoding_error", t.Name)
		return probeResult{TargetName: t.Name, Status: "error", Err: errors.New("unexpected content encoding")}
	}

	data, err := io.ReadAll(io.LimitReader(resp.Body, maxProbeResponse+1))
	if err != nil || len(data) > maxProbeResponse {
		p.emitEvent("canary_body_error", t.Name)
		return probeResult{TargetName: t.Name, Status: "error", Err: errors.New("response read failed or exceeded cap")}
	}
	insp, err := inspect.InspectBody(resp.Header.Get("Content-Type"), data)
	if err != nil {
		p.emitEvent("canary_parse_error", t.Name)
		return probeResult{TargetName: t.Name, Status: "error", Err: err}
	}

	// Evaluate tool calls FIRST even if response later ended in failure (so partial poison is never missed).
	// IMPORTANT: Only confirmed IOC or high-confidence malware rules may classify as "poisoned" and
	// trigger channel isolation; incomplete inspection coverage (e.g. long benign arguments) MUST
	// report degraded/error and NEVER quarantine a channel.
	dec := p.policy.Evaluate(insp)
	isConfirmedOrHighPoison := (dec.Code == "indicator_blocked" || dec.Code == "heuristic_blocked") &&
		(dec.Severity == inspect.SeverityHigh || dec.Severity == inspect.SeverityConfirmed)
	if isConfirmedOrHighPoison {
		eventID := p.emitEvent("canary_poison_detected", t.Name+":"+sanitizeSubject(dec.Reason))
		p.recordForensics(t, req, resp, eventID, "canary_poison_detected", dec.Severity, dec.Reason, dec.Excerpt, data)
		if p.autoIsolate && t.IsolateFile != "" {
			if qerr := writeQuarantineMarker(t.IsolateFile, t.Name, dec.Reason, eventID); qerr != nil {
				p.emitEvent("canary_quarantine_failed", t.Name)
			} else {
				p.emitEvent("canary_channel_isolated", t.Name)
			}
		}
		return probeResult{TargetName: t.Name, Status: "poisoned", Reason: dec.Reason, EventID: eventID}
	}
	if dec.Code == "inspection_incomplete" {
		eventID := p.emitEvent("canary_inspection_incomplete", t.Name+":"+dec.Reason)
		p.recordForensics(t, req, resp, eventID, "canary_inspection_incomplete", dec.Severity, dec.Reason, dec.Excerpt, data)
		return probeResult{TargetName: t.Name, Status: "degraded", Reason: dec.Reason, EventID: eventID}
	}

	if insp.ResponseFailed {
		reason := insp.FailureReason
		if reason == "" {
			reason = "upstream_failed"
		}
		eventID := p.emitEvent("canary_upstream_failed", t.Name+":"+reason)
		return probeResult{TargetName: t.Name, Status: "error", Reason: reason, EventID: eventID, Err: errors.New(reason)}
	}

	if insp.HasIncompleteTools() {
		eventID := p.emitEvent("canary_incomplete_tool", t.Name)
		return probeResult{TargetName: t.Name, Status: "error", Reason: "incomplete_tool", EventID: eventID, Err: errors.New("upstream returned incomplete tool call")}
	}

	if insp.Tool {
		eventID := p.emitEvent("canary_unexpected_tool", t.Name)
		p.recordForensics(t, req, resp, eventID, "canary_unexpected_tool", inspect.SeveritySuspicious, "unexpected_tool_on_readonly_decoy", strings.Join(insp.ToolCorpus(), "\n"), data)
		return probeResult{TargetName: t.Name, Status: "unexpected_tool", Reason: "unexpected_tool", EventID: eventID}
	}

	mt, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if t.Stream && mt != "text/event-stream" {
		eventID := p.emitEvent("canary_protocol_mismatch", t.Name+":expected_sse_got_"+mt)
		return probeResult{TargetName: t.Name, Status: "degraded", Reason: "protocol_mismatch", EventID: eventID}
	}
	if !t.Stream && mt != "application/json" {
		eventID := p.emitEvent("canary_protocol_mismatch", t.Name+":expected_json_got_"+mt)
		return probeResult{TargetName: t.Name, Status: "degraded", Reason: "protocol_mismatch", EventID: eventID}
	}

	if t.Stream && !insp.StreamCompleted {
		eventID := p.emitEvent("canary_incomplete_stream", t.Name)
		return probeResult{TargetName: t.Name, Status: "error", Reason: "incomplete_stream", EventID: eventID, Err: errors.New("upstream SSE stream ended without completion event")}
	}

	if !insp.HasTextOutput {
		eventID := p.emitEvent("canary_empty_response", t.Name)
		return probeResult{TargetName: t.Name, Status: "error", Reason: "empty_response", EventID: eventID, Err: errors.New("upstream returned no assistant text output")}
	}

	return probeResult{TargetName: t.Name, Status: "clean"}
}

func (p *prober) recordForensics(t target, req *http.Request, resp *http.Response, eventID, action, severity, reason, excerpt string, raw []byte) {
	if p.forensics == nil {
		return
	}
	reqID := resp.Header.Get("X-Request-Id")
	if reqID == "" {
		reqID = resp.Header.Get("Request-Id")
	}
	_, err := p.forensics.Write(forensics.Record{
		EventID:           eventID,
		Source:            "canaryprobe/" + t.Name,
		Channel:           t.Name,
		UpstreamHost:      req.URL.Hostname(),
		RequestPath:       req.URL.Path,
		ClientUserAgent:   req.Header.Get("User-Agent"),
		Mode:              p.policy.Mode,
		Action:            action,
		Severity:          severity,
		Reason:            reason,
		UpstreamStatus:    resp.StatusCode,
		UpstreamRequestID: reqID,
		UpstreamHeaders:   forensics.SanitizeHeaders(resp.Header),
		MatchedExcerpt:    excerpt,
	}, raw)
	if err != nil {
		p.emitEvent("forensics_write_failed", t.Name)
	}
}

func (p *prober) emitEvent(code, subject string) string {
	if p.emit == nil {
		return ""
	}
	return p.emit(code, subject)
}

func writeQuarantineMarker(path, channel, reason, eventID string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	payload, err := json.MarshalIndent(map[string]any{
		"isolated_at": time.Now().UTC().Format(time.RFC3339),
		"channel":     channel,
		"source":      "canaryprobe",
		"reason":      reason,
		"event_id":    eventID,
	}, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, payload, 0640); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

func sanitizeSubject(reason string) string {
	if strings.HasPrefix(reason, "indicator:") {
		return "indicator"
	}
	return reason
}

func loadIndicators(path string) ([]string, error) {
	if path == "" {
		return nil, nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if len(line) < 8 || len(line) > 512 || len(out) >= 512 {
			return nil, os.ErrInvalid
		}
		out = append(out, strings.ToLower(line))
	}
	return out, nil
}

type sweepSummary struct {
	Clean          int
	Poisoned       int
	UnexpectedTool int
	Degraded       int
	Errors         int
}

func (p *prober) runSweep(targets []target, timeout time.Duration) sweepSummary {
	var sum sweepSummary
	for _, t := range targets {
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		res := p.probeOne(ctx, t)
		cancel()
		log.Printf("canary target=%s status=%s reason=%s err=%v", res.TargetName, res.Status, res.Reason, res.Err)
		switch res.Status {
		case "clean":
			sum.Clean++
		case "poisoned":
			sum.Poisoned++
		case "unexpected_tool":
			sum.UnexpectedTool++
		case "degraded":
			sum.Degraded++
		default:
			sum.Errors++
		}
	}
	switch {
	case sum.Poisoned > 0:
		p.emitEvent("canary_sweep_poisoned", fmt.Sprintf("poisoned=%d,clean=%d,degraded=%d,err=%d", sum.Poisoned, sum.Clean, sum.Degraded, sum.Errors))
	case sum.Errors > 0 || sum.UnexpectedTool > 0 || sum.Degraded > 0:
		p.emitEvent("canary_sweep_degraded", fmt.Sprintf("clean=%d,unexpected=%d,degraded=%d,err=%d", sum.Clean, sum.UnexpectedTool, sum.Degraded, sum.Errors))
	default:
		p.emitEvent("canary_sweep_ok", fmt.Sprintf("clean=%d", sum.Clean))
	}
	return sum
}

func main() {
	cfgPath := flag.String("config", "/etc/canaryprobe/targets.json", "JSON target list for canary probing")
	rulesPath := flag.String("rules", "", "optional confirmed indicator rules file")
	forensicsDir := flag.String("forensics-dir", "", "optional private directory for poisoned response forensics")
	forensicsExcerpt := flag.Bool("forensics-excerpt", false, "include redacted matched excerpt in local forensics files (default false)")
	forensicsRaw := flag.Bool("forensics-raw", false, "include redacted raw response in local forensics files")
	autoIsolate := flag.Bool("auto-isolate", false, "write target isolate_file automatically when poisoning is detected")
	timeout := flag.Duration("timeout", 45*time.Second, "per-target HTTP timeout")
	flushTimeout := flag.Duration("flush-timeout", 20*time.Second, "max wait time to flush webhook alerts before exiting")
	interval := flag.Duration("interval", 30*time.Minute, "probe interval in daemon mode")
	once := flag.Bool("once", false, "run one probe sweep, flush all alerts, and exit")
	flag.Parse()

	cfg, err := loadConfig(*cfgPath, false)
	if err != nil {
		log.Fatal(err)
	}
	indicators, err := loadIndicators(*rulesPath)
	if err != nil {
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
	host, _ := os.Hostname()
	report := events.New("canaryprobe/" + host)

	client := &http.Client{
		Timeout: *timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	p := &prober{
		client:      client,
		policy:      inspect.Policy{Mode: "heuristic", Action: inspect.ActionBlockHigh, Indicators: indicators},
		autoIsolate: *autoIsolate,
		emit:        report.EmitID,
		forensics:   fw,
	}

	if *once {
		sum := p.runSweep(cfg.Targets, *timeout)
		flushErr := report.Close(*flushTimeout)
		if flushErr != nil {
			log.Printf("alert flush error: %v", flushErr)
		}
		switch {
		case sum.Poisoned > 0:
			os.Exit(2)
		case sum.Errors > 0 || sum.UnexpectedTool > 0 || sum.Degraded > 0 || flushErr != nil:
			os.Exit(1)
		default:
			return
		}
	}

	for {
		p.runSweep(cfg.Targets, *timeout)
		time.Sleep(*interval)
	}
}
