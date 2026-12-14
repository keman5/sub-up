package main

import (
	"bufio"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"local/security/internal/events"
)

const defaults = "/etc/passwd,/etc/group,/etc/sudoers,/etc/sudoers.d/*,/etc/ssh/sshd_config,/etc/ssh/sshd_config.d/*.conf,/root/.ssh/authorized_keys,/home/*/.ssh/authorized_keys,/etc/crontab,/etc/cron.d/*,/var/spool/cron/crontabs/*,/etc/systemd/system/*.service,/etc/systemd/system/*.timer,/etc/systemd/system/*.d/*.conf,/etc/docker/daemon.json"

type snapshot map[string]string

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

func scan(patterns []string) (snapshot, error) {
	next := snapshot{}
	for _, pattern := range patterns {
		if !filepath.IsAbs(pattern) {
			return nil, errors.New("absolute paths required")
		}
		paths, err := filepath.Glob(pattern)
		if err != nil {
			return nil, err
		}
		for _, path := range paths {
			value, err := fingerprint(path)
			if err != nil {
				return nil, err
			}
			next[path] = value
		}
	}
	return next, nil
}

func changes(base, prev, next snapshot, emit func(string, string)) {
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
		if _, ok := next[p]; !ok {
			if base[p] == "" {
				emit("file_restored", p)
			} else {
				emit("file_removed", p)
			}
		}
	}
}

// Read only Falco JSON records. The output field can contain full command lines.
func readFalco(in io.Reader, emit func(string, string)) error {
	s := bufio.NewScanner(in)
	s.Buffer(make([]byte, 4096), 1<<20)
	for s.Scan() {
		var e struct{ Priority, Rule string }
		if json.Unmarshal(s.Bytes(), &e) != nil || e.Rule == "" {
			continue
		}
		switch strings.ToLower(e.Priority) {
		case "emergency", "alert", "critical", "error", "warning":
			emit("falco_alert", e.Rule)
		}
	}
	return s.Err()
}

func followFalco(report *events.Reporter) {
	for {
		cmd := exec.Command("journalctl", "--follow", "--lines=0", "--output=cat", "--unit=falco.service")
		pipe, err := cmd.StdoutPipe()
		if err == nil && cmd.Start() == nil {
			if readFalco(pipe, report.Emit) != nil {
				_ = cmd.Process.Kill()
			}
			_ = cmd.Wait()
		}
		report.Emit("falco_feed_lost", "falco.service")
		time.Sleep(30 * time.Second)
	}
}

func main() {
	baseline := flag.String("baseline", "/etc/hostwatch/baseline.json", "trusted baseline file")
	initMode := flag.Bool("init", false, "create a new baseline without replacing any file")
	patterns := flag.String("paths", defaults, "comma-separated absolute file patterns")
	falco := flag.Bool("falco", false, "monitor falco.service JSON journal")
	flag.Parse()
	paths := strings.Split(*patterns, ",")
	if *initMode {
		current, err := scan(paths)
		if err != nil {
			log.Fatal(err)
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
	if *falco {
		go followFalco(report)
	}
	prev := base
	for tick := 0; ; tick++ {
		next, err := scan(paths)
		if err != nil {
			report.Emit("scan_failed", "baseline")
		} else {
			changes(base, prev, next, report.Emit)
			prev = next
		}
		if tick%2 == 0 {
			if *falco && exec.Command("systemctl", "is-active", "--quiet", "falco.service").Run() != nil {
				report.Emit("falco_inactive", "falco.service")
			}
			report.Emit("heartbeat", "host")
		}
		time.Sleep(30 * time.Second)
	}
}
