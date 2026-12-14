package main

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"

	"local/security/internal/events"
)

const defaults = "/etc/passwd,/etc/group,/etc/sudoers,/etc/sudoers.d/*,/etc/ssh/sshd_config,/etc/ssh/sshd_config.d/*.conf,/root/.ssh/authorized_keys,/home/*/.ssh/authorized_keys,/etc/crontab,/etc/cron.d/*,/var/spool/cron/crontabs/*,/etc/systemd/system/*.service,/etc/systemd/system/*.timer,/etc/systemd/system/*.d/*.conf,/etc/docker/daemon.json"

type snapshot map[string]string

// subsystemHealth tracks independent health of each hostwatch monitor so a healthy
// heartbeat never masks a broken FIM, procwatch, baseline, or Falco subsystem.
type subsystemHealth struct {
	mu             sync.Mutex
	baselineOK     bool
	fimOK          bool
	procEnabled    bool
	procOK         bool
	falcoOn        bool
	falcoServiceOK bool
	falcoFeedOK    bool
	falcoParseOK   bool
}

func newSubsystemHealth(procEnabled, falcoEnabled bool) *subsystemHealth {
	return &subsystemHealth{
		baselineOK:     true,
		fimOK:          true,
		procEnabled:    procEnabled,
		procOK:         true,
		falcoOn:        falcoEnabled,
		falcoServiceOK: !falcoEnabled,
		falcoFeedOK:    !falcoEnabled,
		falcoParseOK:   true,
	}
}

func (h *subsystemHealth) setBaseline(ok bool)     { h.mu.Lock(); h.baselineOK = ok; h.mu.Unlock() }
func (h *subsystemHealth) setFIM(ok bool)          { h.mu.Lock(); h.fimOK = ok; h.mu.Unlock() }
func (h *subsystemHealth) setProc(ok bool)         { h.mu.Lock(); h.procOK = ok; h.mu.Unlock() }
func (h *subsystemHealth) setFalcoService(ok bool) { h.mu.Lock(); h.falcoServiceOK = ok; h.mu.Unlock() }
func (h *subsystemHealth) setFalcoFeed(ok bool)    { h.mu.Lock(); h.falcoFeedOK = ok; h.mu.Unlock() }
func (h *subsystemHealth) setFalcoParse(ok bool)   { h.mu.Lock(); h.falcoParseOK = ok; h.mu.Unlock() }

func (h *subsystemHealth) summary() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	var degraded []string
	if !h.baselineOK {
		degraded = append(degraded, "baseline")
	}
	if !h.fimOK {
		degraded = append(degraded, "fim")
	}
	if h.procEnabled && !h.procOK {
		degraded = append(degraded, "procwatch")
	}
	if h.falcoOn && (!h.falcoServiceOK || !h.falcoFeedOK || !h.falcoParseOK) {
		degraded = append(degraded, "falco")
	}
	if len(degraded) == 0 {
		return "ok"
	}
	return "degraded:" + strings.Join(degraded, ",")
}

func fingerprint(path string) (string, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return "", err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		target, err := os.Readlink(path)
		return "link:" + target, err
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("not regular: %s", path)
	}
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	const limit = 8 << 20
	n, err := io.Copy(h, io.LimitReader(f, limit+1))
	if err != nil {
		return "", err
	}
	if n > limit {
		return "", errors.New("watched file too large")
	}
	return fmt.Sprintf("%o:%x", info.Mode(), h.Sum(nil)), nil
}

func parsePatterns(baseList, extraList string) []string {
	var out []string
	seen := make(map[string]struct{})
	for _, raw := range []string{baseList, extraList} {
		for _, p := range strings.Split(raw, ",") {
			p = strings.TrimSpace(p)
			if p == "" {
				continue
			}
			if _, ok := seen[p]; ok {
				continue
			}
			seen[p] = struct{}{}
			out = append(out, p)
		}
	}
	return out
}

// scan evaluates all absolute glob patterns. A single unreadable file records
// a partial failure without aborting inspection of all other files.
func scan(patterns []string) (snapshot, []string, error) {
	next := snapshot{}
	var failed []string
	for _, pattern := range patterns {
		if !filepath.IsAbs(pattern) {
			return nil, nil, errors.New("absolute paths required")
		}
		paths, err := filepath.Glob(pattern)
		if err != nil {
			return nil, nil, err
		}
		for _, path := range paths {
			info, err := os.Lstat(path)
			if err != nil {
				failed = append(failed, path)
				continue
			}
			if info.IsDir() {
				continue
			}
			value, err := fingerprint(path)
			if err != nil {
				failed = append(failed, path)
				continue
			}
			next[path] = value
		}
	}
	return next, failed, nil
}

func changes(base, prev, next snapshot, skipRemoved map[string]bool, emit func(string, string)) {
	for p, v := range next {
		if prev[p] == v {
			continue
		}
		switch {
		case base[p] == v:
			emit("file_restored", p)
		case base[p] == "":
			emit("file_added", p)
		default:
			emit("file_changed", p)
		}
	}
	for p := range prev {
		if skipRemoved[p] {
			continue
		}
		if _, ok := next[p]; !ok {
			if base[p] == "" {
				emit("file_restored", p)
			} else {
				emit("file_removed", p)
			}
		}
	}
}

// readFalco parses Falco JSON journal lines. If Falco emits non-JSON plain text
// (e.g. json_output disabled in falco.yaml), it marks parse health degraded and
// emits falco_parse_failed instead of silently ignoring all alerts.
func readFalco(in io.Reader, emit func(string, string), onParseHealth func(bool)) error {
	s := bufio.NewScanner(in)
	s.Buffer(make([]byte, 4096), 1<<20)
	parseDegraded := false
	for s.Scan() {
		raw := strings.TrimSpace(s.Text())
		if raw == "" {
			continue
		}
		var e struct {
			Priority string `json:"priority"`
			Rule     string `json:"rule"`
			Time     string `json:"time"`
		}
		if json.Unmarshal([]byte(raw), &e) != nil || (e.Rule == "" && e.Priority == "" && e.Time == "") {
			if onParseHealth != nil {
				onParseHealth(false)
			}
			if !parseDegraded {
				emit("falco_parse_failed", "non_json_output")
				parseDegraded = true
			}
			continue
		}
		if e.Rule == "" || e.Priority == "" {
			continue
		}
		// The previous journal reader may have ended while degraded.
		parseDegraded = false
		if onParseHealth != nil {
			onParseHealth(true)
		}
		switch strings.ToLower(e.Priority) {
		case "emergency", "alert", "critical", "error", "warning":
			emit("falco_alert", e.Rule)
		}
	}
	return s.Err()
}

func followFalco(ctx context.Context, report *events.Reporter, health *subsystemHealth) {
	for {
		if ctx.Err() != nil {
			return
		}
		cmd := exec.CommandContext(ctx, "journalctl", "--follow", "--lines=0", "--output=cat", "--unit=falco.service")
		pipe, err := cmd.StdoutPipe()
		if err == nil && cmd.Start() == nil {
			health.setFalcoFeed(true)
			if readFalco(pipe, report.Emit, health.setFalcoParse) != nil {
				_ = cmd.Process.Kill()
			}
			_ = cmd.Wait()
		}
		if ctx.Err() != nil {
			return
		}
		health.setFalcoFeed(false)
		report.Emit("falco_feed_lost", "falco.service")
		select {
		case <-ctx.Done():
			return
		case <-time.After(30 * time.Second):
		}
	}
}

func main() {
	baseline := flag.String("baseline", "/etc/hostwatch/baseline.json", "trusted baseline file")
	initMode := flag.Bool("init", false, "create a new baseline without replacing any file")
	patterns := flag.String("paths", defaults, "comma-separated absolute file patterns")
	extraPaths := flag.String("extra-paths", "", "additional comma-separated absolute file patterns appended to -paths (e.g. business configs/binaries)")
	falco := flag.Bool("falco", false, "monitor falco.service JSON journal")
	procWatch := flag.Bool("procwatch", runtime.GOOS == "linux", "monitor Linux /proc for masqueraded processes and /tmp or deleted-binary execution")
	procRoot := flag.String("proc-root", "/proc", "procfs mount path for -procwatch")
	scanInterval := flag.Duration("scan-interval", 30*time.Second, "FIM and procwatch scan interval")
	heartbeatInterval := flag.Duration("heartbeat-interval", time.Minute, "heartbeat emission interval")
	flag.Parse()

	paths := parsePatterns(*patterns, *extraPaths)
	if *initMode {
		current, failed, err := scan(paths)
		if err != nil {
			log.Fatal(err)
		}
		if len(failed) > 0 {
			log.Fatalf("refusing baseline with unreadable paths: %v", failed)
		}
		if len(current) == 0 {
			log.Fatal("refusing empty baseline")
		}
		f, err := os.OpenFile(*baseline, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if err != nil {
			log.Fatal(err)
		}
		if err = json.NewEncoder(f).Encode(current); err != nil {
			log.Fatal(err)
		}
		if err = f.Close(); err != nil {
			log.Fatal(err)
		}
		return
	}

	baselineFP, err := fingerprint(*baseline)
	if err != nil {
		log.Fatal(err)
	}
	data, err := os.ReadFile(*baseline)
	if err != nil {
		log.Fatal(err)
	}
	var base snapshot
	if json.Unmarshal(data, &base) != nil || len(base) == 0 {
		log.Fatal("invalid baseline")
	}
	host, err := os.Hostname()
	if err != nil {
		log.Fatal(err)
	}
	report := events.New("hostwatch/" + host)
	health := newSubsystemHealth(*procWatch, *falco)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	if *falco {
		go followFalco(ctx, report, health)
	}

	hbInterval := *heartbeatInterval
	if hbInterval < 10*time.Second {
		hbInterval = 10 * time.Second
	}
	go func() {
		ticker := time.NewTicker(hbInterval)
		defer ticker.Stop()
		for {
			if *falco {
				active := exec.Command("systemctl", "is-active", "--quiet", "falco.service").Run() == nil
				health.setFalcoService(active)
				if !active {
					report.Emit("falco_inactive", "falco.service")
				}
			}
			report.Emit("heartbeat", health.summary())
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()

	interval := *scanInterval
	if interval < 5*time.Second {
		interval = 5 * time.Second
	}

	prev := base
	baselineTampered := false
	seenProc := make(map[string]struct{})
	seenReadFailed := make(map[string]struct{})

	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		if curFP, err := fingerprint(*baseline); err != nil || curFP != baselineFP {
			health.setBaseline(false)
			if !baselineTampered {
				report.Emit("baseline_tampered", *baseline)
				baselineTampered = true
			}
		} else {
			health.setBaseline(true)
			if baselineTampered {
				report.Emit("baseline_restored", *baseline)
				baselineTampered = false
			}
		}

		next, failedPaths, err := scan(paths)
		if err != nil {
			health.setFIM(false)
			report.Emit("scan_failed", "baseline")
		} else {
			health.setFIM(len(failedPaths) == 0)
			skipRemoved := make(map[string]bool, len(failedPaths))
			activeFailed := make(map[string]struct{}, len(failedPaths))
			for _, fp := range failedPaths {
				skipRemoved[fp] = true
				activeFailed[fp] = struct{}{}
				if _, already := seenReadFailed[fp]; !already {
					report.Emit("scan_file_failed", fp)
				}
			}
			seenReadFailed = activeFailed
			changes(base, prev, next, skipRemoved, report.Emit)
			for fp := range skipRemoved {
				if old, ok := prev[fp]; ok {
					next[fp] = old
				}
			}
			prev = next
		}

		if *procWatch {
			findings, perr := scanProc(*procRoot)
			if perr != nil {
				health.setProc(false)
				report.Emit("procwatch_failed", *procRoot)
			} else {
				health.setProc(true)
				active := make(map[string]struct{}, len(findings))
				for _, f := range findings {
					active[f.Key] = struct{}{}
					if _, already := seenProc[f.Key]; !already {
						report.Emit(f.Code, f.Subject)
					}
				}
				seenProc = active
			}
		}

		select {
		case <-ctx.Done():
			if err := report.Close(10 * time.Second); err != nil {
				log.Printf("alert flush error during shutdown: %v", err)
			}
			return
		case <-ticker.C:
		}
	}
}
