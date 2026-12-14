package main

import (
	"flag"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"local/security/internal/events"
)

const maxResponse = 4 << 20

var endpoint = regexp.MustCompile(`^/(v1/(responses|chat/completions|messages)|v1(beta)?/models/[a-zA-Z0-9_.-]+:(streamGenerateContent|generateContent))$`)

type guard struct {
	upstream   *url.URL
	client     *http.Client
	mode       string
	indicators []string
	circuit    *breaker
	emit       func(string, string)
	slots      chan struct{}
}

func reject(w http.ResponseWriter, code int) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_, _ = io.WriteString(w, `{"error":{"type":"guard_error","message":"Response unavailable by gateway policy"}}`)
}

func (g *guard) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != "POST" || !endpoint.MatchString(r.URL.Path) || r.Header.Get("Upgrade") != "" {
		reject(w, 403)
		return
	}
	if g.circuit.blocked() {
		reject(w, 503)
		return
	}
	select {
	case g.slots <- struct{}{}:
		defer func() { <-g.slots }()
	default:
		reject(w, 503)
		return
	}
	target := *g.upstream
	target.Path = strings.TrimSuffix(target.Path, "/") + r.URL.Path
	target.RawQuery = r.URL.RawQuery
	req, err := http.NewRequestWithContext(r.Context(), "POST", target.String(), http.MaxBytesReader(w, r.Body, 32<<20))
	if err != nil {
		reject(w, 400)
		return
	}
	req.ContentLength = r.ContentLength
	for _, key := range []string{"Authorization", "Content-Type", "Accept", "X-Api-Key", "X-Goog-Api-Key", "Anthropic-Version", "Anthropic-Beta", "OpenAI-Beta", "OpenAI-Organization", "OpenAI-Project", "User-Agent"} {
		for _, v := range r.Header.Values(key) {
			req.Header.Add(key, v)
		}
	}
	req.Header.Set("Accept-Encoding", "identity")
	resp, err := g.client.Do(req)
	if err != nil {
		g.emit("upstream_error", "transport")
		reject(w, 502)
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		if resp.StatusCode >= 400 && resp.StatusCode <= 599 {
			if v := resp.Header.Get("Retry-After"); v != "" {
				w.Header().Set("Retry-After", v)
			}
			reject(w, resp.StatusCode)
		} else {
			reject(w, 502)
		}
		return
	}
	// Never write upstream bytes before the policy decision, even for SSE.
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponse+1))
	if err != nil || len(data) > maxResponse || resp.Header.Get("Content-Encoding") != "" && resp.Header.Get("Content-Encoding") != "identity" {
		g.emit("inspection_failed", "body")
		reject(w, 502)
		return
	}
	result, err := inspect(resp.Header.Get("Content-Type"), data)
	if err != nil {
		g.emit("inspection_failed", "format")
		reject(w, 502)
		return
	}
	if result.tool {
		if indicator := result.match(g.indicators); indicator != "" {
			g.emit("indicator_blocked", "tool")
			tripped, err := g.circuit.hit(indicator, time.Now())
			if tripped {
				g.emit("channel_isolated", "tool")
			}
			if err != nil {
				g.emit("isolation_persist_failed", "state")
			}
			reject(w, 403)
			return
		}
		if g.mode == "strict" {
			g.emit("tool_blocked", "tool")
			reject(w, 403)
			return
		}
	}
	if g.circuit.blocked() {
		reject(w, 503)
		return
	}
	for _, key := range []string{"Content-Type", "X-Request-Id", "Request-Id", "Cache-Control"} {
		if v := resp.Header.Get(key); v != "" {
			w.Header().Set(key, v)
		}
	}
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(data)
}

func main() {
	listen := flag.String("listen", "127.0.0.1:9701", "loopback address")
	upstream := flag.String("upstream", "", "fixed HTTPS base URL without /v1")
	channel := flag.String("channel", "", "unique channel label")
	state := flag.String("state", "/var/lib/responseguard", "private persistent state directory")
	mode := flag.String("mode", "strict", "strict or indicators")
	rules := flag.String("rules", "", "file of known high-risk indicators, one per line")
	flag.Parse()
	host, _, err := net.SplitHostPort(*listen)
	if err != nil || !net.ParseIP(host).IsLoopback() {
		log.Fatal("listen on loopback only")
	}
	u, err := url.Parse(*upstream)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		log.Fatal("invalid upstream")
	}
	if !regexp.MustCompile(`^[a-zA-Z0-9_-]{1,64}$`).MatchString(*channel) {
		log.Fatal("invalid channel")
	}
	if *mode != "strict" && *mode != "indicators" {
		log.Fatal("invalid mode")
	}
	var indicators []string
	if *rules != "" {
		data, err := os.ReadFile(*rules)
		if err != nil {
			log.Fatal(err)
		}
		for _, line := range strings.Split(string(data), "\n") {
			line = strings.TrimSpace(line)
			if line == "" || strings.HasPrefix(line, "#") {
				continue
			}
			if len(line) < 8 || len(line) > 512 || len(indicators) >= 128 {
				log.Fatal("invalid rules: require 8-512 bytes, max 128 lines")
			}
			indicators = append(indicators, strings.ToLower(line))
		}
	}
	if *mode == "indicators" && len(indicators) == 0 {
		log.Fatal("indicators mode requires rules")
	}
	if err := os.MkdirAll(*state, 0700); err != nil {
		log.Fatal(err)
	}
	b := &breaker{path: filepath.Join(*state, *channel+".isolated")}
	if _, err := os.Stat(b.path); err == nil {
		b.open = true
	} else if !os.IsNotExist(err) {
		log.Fatal(err)
	}
	report := events.New("responseguard/" + *channel)
	client := &http.Client{Timeout: 3 * time.Minute, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	g := &guard{upstream: u, client: client, mode: *mode, indicators: indicators, circuit: b, emit: report.Emit, slots: make(chan struct{}, 4)}
	go func() {
		for {
			if b.blocked() {
				report.Emit("heartbeat", "isolated")
			} else {
				report.Emit("heartbeat", *mode)
			}
			time.Sleep(time.Minute)
		}
	}()
	s := http.Server{Addr: *listen, Handler: g, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 60 * time.Second, WriteTimeout: 4 * time.Minute, IdleTimeout: 60 * time.Second}
	log.Fatal(s.ListenAndServe())
}
