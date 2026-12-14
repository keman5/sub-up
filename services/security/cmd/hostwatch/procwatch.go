package main

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

type procFinding struct {
	Key     string
	Code    string
	Subject string
}

var masqueradeNames = map[string]string{
	"/sbin/init":      "/sbin/init",
	"init":            "/sbin/init",
	"/lib/systemd/systemd": "/lib/systemd/systemd",
	"systemd":         "/usr/lib/systemd/systemd",
	"sshd":            "/usr/sbin/sshd",
	"syslogd":         "/usr/sbin/syslogd",
	"rsyslogd":        "/usr/sbin/rsyslogd",
	"cron":            "/usr/sbin/cron",
	"launchd":         "/sbin/launchd",
}

// scanProc inspects a Linux-style /proc tree for masqueraded process names,
// binaries executed from temp/shm/memfd locations, and self-deleted userland payloads.
func scanProc(procRoot string) ([]procFinding, error) {
	entries, err := os.ReadDir(procRoot)
	if err != nil {
		return nil, err
	}
	var findings []procFinding
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		pid, err := strconv.Atoi(entry.Name())
		if err != nil || pid <= 0 {
			continue
		}
		pidDir := filepath.Join(procRoot, entry.Name())
		exe, err := os.Readlink(filepath.Join(pidDir, "exe"))
		if err != nil || exe == "" {
			// Kernel threads or processes that exited/are unreadable.
			continue
		}
		rawCmd, _ := os.ReadFile(filepath.Join(pidDir, "cmdline"))
		argv0 := extractArgv0(rawCmd)

		cleanExe := strings.TrimSuffix(exe, " (deleted)")
		isDeleted := strings.HasSuffix(exe, " (deleted)")

		// 1. Check process masquerading (e.g., non-PID-1 claiming /sbin/init or [kworker],
		//    or argv0 claiming a core system binary while exe points elsewhere).
		if isMasquerade(pid, argv0, cleanExe) {
			subj := fmt.Sprintf("pid=%d argv0=%s exe=%s", pid, sanitizeToken(argv0), sanitizeToken(exe))
			findings = append(findings, procFinding{
				Key:     fmt.Sprintf("masq:%d:%s:%s", pid, argv0, exe),
				Code:    "proc_masquerade",
				Subject: subj,
			})
			continue
		}

		// 2. Check execution from volatile/temp locations or memfd.
		if isVolatileExecPath(cleanExe) {
			subj := fmt.Sprintf("pid=%d exe=%s", pid, sanitizeToken(exe))
			findings = append(findings, procFinding{
				Key:     fmt.Sprintf("tmp:%d:%s", pid, exe),
				Code:    "proc_tmp_exec",
				Subject: subj,
			})
			continue
		}

		// 3. Check self-deleted executables outside standard system package directories
		//    (avoids noisy alerts on /usr/sbin/* right after apt/yum upgrades).
		if isDeleted && !isStandardSystemBinary(cleanExe) {
			subj := fmt.Sprintf("pid=%d exe=%s", pid, sanitizeToken(exe))
			findings = append(findings, procFinding{
				Key:     fmt.Sprintf("del:%d:%s", pid, exe),
				Code:    "proc_deleted_exec",
				Subject: subj,
			})
		}
	}
	return findings, nil
}

func extractArgv0(cmdline []byte) string {
	if len(cmdline) == 0 {
		return ""
	}
	part, _, _ := bytes.Cut(cmdline, []byte{0})
	return strings.TrimSpace(string(part))
}

func isMasquerade(pid int, argv0, cleanExe string) bool {
	if argv0 == "" {
		return false
	}
	// Handle space-padded argv[0] spoofing (e.g. "/sbin/init -f\x00").
	if fields := strings.Fields(argv0); len(fields) > 0 {
		argv0 = fields[0]
	}
	// Userspace process with an /proc/<pid>/exe cannot legitimately pretend to be a kernel thread [kworker/...].
	if strings.HasPrefix(argv0, "[") && strings.HasSuffix(argv0, "]") {
		return true
	}
	baseArg := filepath.Base(argv0)
	baseExe := filepath.Base(cleanExe)

	// Any process other than PID 1 claiming /sbin/init is a classic RAT masquerade.
	if (argv0 == "/sbin/init" || baseArg == "init") && pid != 1 {
		if !strings.HasPrefix(cleanExe, "/sbin/") && !strings.HasPrefix(cleanExe, "/usr/sbin/") && !strings.HasPrefix(cleanExe, "/lib/systemd/") && !strings.HasPrefix(cleanExe, "/usr/lib/systemd/") {
			return true
		}
		if baseExe != "init" && baseExe != "systemd" {
			return true
		}
	}

	if _, sensitive := masqueradeNames[argv0]; sensitive || masqueradeNames[baseArg] != "" {
		// Allow legitimate symlinks like /sbin/init -> /lib/systemd/systemd on PID 1,
		// or exact binary base match in standard system paths.
		if pid == 1 && (baseExe == "systemd" || baseExe == "init") {
			return false
		}
		if baseArg == baseExe && isStandardSystemBinary(cleanExe) {
			return false
		}
		// Any other process claiming to be sshd/systemd/cron/init from a mismatched binary.
		if isVolatileExecPath(cleanExe) || baseArg != baseExe {
			return true
		}
	}
	return false
}

func isVolatileExecPath(path string) bool {
	for _, prefix := range []string{"/tmp/", "/var/tmp/", "/dev/shm/", "/run/shm/", "/private/tmp/", "memfd:"} {
		if strings.HasPrefix(path, prefix) {
			return true
		}
	}
	return false
}

func isStandardSystemBinary(path string) bool {
	for _, prefix := range []string{"/usr/bin/", "/usr/sbin/", "/bin/", "/sbin/", "/usr/lib/", "/lib/"} {
		if strings.HasPrefix(path, prefix) {
			return true
		}
	}
	return false
}

func sanitizeToken(s string) string {
	s = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f || r == ' ' {
			return '_'
		}
		return r
	}, s)
	if len(s) > 160 {
		return s[:160]
	}
	return s
}
