package main

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func TestIntegrityExtraPathsAndPartialFailureResilience(t *testing.T) {
	dir := t.TempDir()
	extraDir := t.TempDir()
	paths := parsePatterns(filepath.Join(dir, "*"), filepath.Join(extraDir, "*"))
	write := func(root, name, value string) {
		if err := os.WriteFile(filepath.Join(root, name), []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(dir, "original", "one")
	write(extraDir, "compose.yml", "image: sub2api:v1")
	if err := os.Mkdir(filepath.Join(dir, "subdir"), 0700); err != nil {
		t.Fatal(err)
	}

	base, failed, err := scan(paths)
	if err != nil || len(failed) != 0 {
		t.Fatal(err, failed)
	}
	if len(base) != 2 {
		t.Fatalf("expected 2 watched files, got %d", len(base))
	}

	// Create a non-regular FIFO inside watched dir to simulate a per-file failure without aborting healthy files.
	fifo := filepath.Join(dir, "broken.fifo")
	if err := syscall.Mkfifo(fifo, 0600); err != nil {
		t.Fatal(err)
	}
	write(dir, "original", "two")
	write(dir, "added", "different")

	next, failed, err := scan(paths)
	if err != nil {
		t.Fatalf("single unreadable/non-regular file aborted whole scan: %v", err)
	}
	if len(failed) != 1 || failed[0] != fifo {
		t.Fatalf("expected 1 failed path (%s), got %v", fifo, failed)
	}

	seen := map[string]int{}
	emit := func(code, subject string) { seen[code]++ }
	skip := map[string]bool{fifo: true}
	changes(base, base, next, skip, emit)
	changes(base, next, next, skip, emit)
	// Simulate another file failing read: must NOT emit false file_removed when skipped.
	skipAll := map[string]bool{filepath.Join(dir, "original"): true}
	changes(base, next, snapshot{}, skipAll, emit)
	if seen["file_added"] != 1 || seen["file_changed"] != 1 || seen["file_removed"] != 1 || seen["file_restored"] != 1 {
		t.Fatal(seen)
	}
}

func TestFalcoPrivacyAndNonJSONParseDegradation(t *testing.T) {
	data := `{"priority":"Notice","rule":"ignore"}
{"priority":"Warning","rule":"alert","output":"sensitive"}
`
	n := 0
	parseHealthy := true
	err := readFalco(strings.NewReader(data), func(code, subject string) {
		if code != "falco_alert" || subject != "alert" {
			t.Errorf("unexpected event %s %s", code, subject)
		}
		n++
	}, func(ok bool) { parseHealthy = ok })
	if err != nil || n != 1 || !parseHealthy {
		t.Fatal(err, n, parseHealthy)
	}

	// Plain-text (non-JSON) Falco output must trigger falco_parse_failed and degrade health!
	h := newSubsystemHealth(false, true)
	h.setFalcoService(true)
	h.setFalcoFeed(true)
	if h.summary() != "ok" {
		t.Fatalf("expected ok before bad lines, got %s", h.summary())
	}
	var parseCodes []string
	plainLogs := "17:40:00.123: Critical Process masquerade detected\n17:40:01.456: Warning another line\n"
	if err := readFalco(strings.NewReader(plainLogs), func(code, subject string) {
		parseCodes = append(parseCodes, code+":"+subject)
	}, h.setFalcoParse); err != nil {
		t.Fatal(err)
	}
	if len(parseCodes) != 1 || parseCodes[0] != "falco_parse_failed:non_json_output" {
		t.Fatalf("expected single falco_parse_failed event, got %v", parseCodes)
	}
	if h.summary() != "degraded:falco" {
		t.Fatalf("expected degraded:falco on non-JSON Falco output, got %s", h.summary())
	}
	h.setFalcoFeed(false)
	h.setFalcoFeed(true)
	if err := readFalco(strings.NewReader(data), func(string, string) {}, h.setFalcoParse); err != nil || h.summary() != "ok" {
		t.Fatalf("valid feed after reconnect: %s, %v", h.summary(), err)
	}
}

func TestProcWatchDetectsMasqueradeTmpAndDeletedExec(t *testing.T) {
	proc := t.TempDir()
	mkProc := func(pid, exeTarget, cmdline string) {
		t.Helper()
		dir := filepath.Join(proc, pid)
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(exeTarget, filepath.Join(dir, "exe")); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "cmdline"), []byte(cmdline), 0600); err != nil {
			t.Fatal(err)
		}
	}

	mkProc("1", "/lib/systemd/systemd", "/sbin/init\x00")
	mkProc("500", "/usr/sbin/sshd", "sshd: root\x00")
	mkProc("501", "/usr/sbin/cron (deleted)", "/usr/sbin/cron\x00-f\x00")
	mkProc("59907", "/tmp/.font-linux", "/sbin/init\x00--secret-arg\x00")
	mkProc("60001", "/var/tmp/agent", "[kworker/0:1]\x00")
	mkProc("60002", "/dev/shm/dropper", "/dev/shm/dropper\x00")
	mkProc("60003", "/opt/unknown/rat (deleted)", "/opt/unknown/rat\x00")
	mkProc("60004", "/var/cache/rat", "/sbin/init -s\x00")

	findings, err := scanProc(proc)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, f := range findings {
		got[f.Code+":"+strings.Fields(f.Subject)[0]] = f.Subject
		if strings.Contains(f.Subject, "secret-arg") {
			t.Fatalf("procwatch leaked cmdline arguments: %s", f.Subject)
		}
	}
	for _, want := range []string{
		"proc_masquerade:pid=59907",
		"proc_masquerade:pid=60001",
		"proc_tmp_exec:pid=60002",
		"proc_deleted_exec:pid=60003",
		"proc_masquerade:pid=60004",
	} {
		if _, ok := got[want]; !ok {
			t.Errorf("missing expected finding %s; got=%v", want, got)
		}
	}
	if len(findings) != 5 {
		t.Fatalf("expected exactly 5 findings, got %d: %+v", len(findings), findings)
	}
}

func TestSubsystemHealthSummary(t *testing.T) {
	h := newSubsystemHealth(true, true)
	// Before Falco service & feed confirm active, Falco must report degraded (never falsely ok).
	if h.summary() != "degraded:falco" {
		t.Fatalf("expected initial degraded:falco, got %s", h.summary())
	}
	h.setFalcoService(true)
	// Service active alone is NOT enough when journalctl feed is down!
	if h.summary() != "degraded:falco" {
		t.Fatalf("expected degraded:falco when feed is down, got %s", h.summary())
	}
	h.setFalcoFeed(true)
	if h.summary() != "ok" {
		t.Fatalf("expected ok once service and feed are healthy, got %s", h.summary())
	}
	h.setFIM(false)
	h.setProc(false)
	if h.summary() != "degraded:fim,procwatch" {
		t.Fatalf("expected degraded:fim,procwatch, got %s", h.summary())
	}
	h.setFIM(true)
	h.setProc(true)
	if h.summary() != "ok" {
		t.Fatalf("expected recovery to ok, got %s", h.summary())
	}
}
