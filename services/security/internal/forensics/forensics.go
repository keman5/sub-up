// Package forensics persists bounded, credential-scrubbed evidence locally
// only when a security policy observes or blocks an upstream response.
package forensics

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	defaultMaxStoredRaw   = 128 << 10 // 128 KiB cap when raw storage is explicitly opted in
	defaultMaxFiles       = 200
	defaultMaxTotalBytes  = 32 << 20 // 32 MiB total disk cap
	defaultRetentionAge   = 7 * 24 * time.Hour
)

var (
	reSecretBearer = regexp.MustCompile(`(?i)\b(Bearer\s+)[A-Za-z0-9._~+/-]{12,}`)
	reSecretKey    = regexp.MustCompile(`\b(sk-[A-Za-z0-9_-]{16,}|AIza[0-9A-Za-z_-]{20,}|ghp_[A-Za-z0-9]{20,}|AKIA[0-9A-Z]{16})\b`)
)

// Options controls redaction and disk retention for local forensics storage.
type Options struct {
	Dir            string
	IncludeExcerpt bool          // Default false: omit matched snippet unless operator explicitly opts in.
	IncludeRaw     bool          // Default false: store only SHA256 + metadata to minimize sensitive data at rest.
	MaxFiles       int           // Default 200
	MaxTotalBytes  int64         // Default 32 MiB
	MaxAge         time.Duration // Default 7 days
}

// Record stores sanitized forensic evidence for an observed, blocked, or poisoned response.
type Record struct {
	EventID           string            `json:"event_id"`
	UTC               time.Time         `json:"utc"`
	Source            string            `json:"source"`
	Channel           string            `json:"channel"`
	UpstreamHost      string            `json:"upstream_host"`
	RequestPath       string            `json:"request_path"`
	ClientUserAgent   string            `json:"client_user_agent,omitempty"`
	Mode              string            `json:"mode"`
	Action            string            `json:"action"`
	Severity          string            `json:"severity,omitempty"`
	Reason            string            `json:"reason"`
	UpstreamStatus    int               `json:"upstream_status"`
	UpstreamRequestID string            `json:"upstream_request_id,omitempty"`
	UpstreamHeaders   map[string]string `json:"upstream_headers,omitempty"`
	MatchedExcerpt    string            `json:"matched_excerpt,omitempty"`
	RawResponseSHA256 string            `json:"raw_response_sha256"`
	RawResponseBytes  int               `json:"raw_response_bytes"`
	RawResponse       string            `json:"raw_response,omitempty"`
	RawRedacted       bool              `json:"raw_redacted,omitempty"`
	Truncated         bool              `json:"truncated,omitempty"`
}

// Writer persists forensics JSON files into a private directory (0700/0600)
// with automatic secret redaction and bounded disk retention.
type Writer struct {
	mu             sync.Mutex
	dir            string
	includeExcerpt bool
	includeRaw     bool
	maxFiles       int
	maxTotalBytes  int64
	maxAge         time.Duration
}

// NewWriter creates a Writer with safe defaults (metadata + SHA256 only; no excerpt or raw body).
func NewWriter(dir string) (*Writer, error) {
	return NewWriterWithOptions(Options{Dir: dir})
}

// NewWriterWithOptions creates a Writer with explicit redaction and retention controls.
func NewWriterWithOptions(opts Options) (*Writer, error) {
	dir := strings.TrimSpace(opts.Dir)
	if dir == "" {
		return nil, nil
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	if opts.MaxFiles <= 0 {
		opts.MaxFiles = defaultMaxFiles
	}
	if opts.MaxTotalBytes <= 0 {
		opts.MaxTotalBytes = defaultMaxTotalBytes
	}
	if opts.MaxAge <= 0 {
		opts.MaxAge = defaultRetentionAge
	}
	return &Writer{
		dir:            dir,
		includeExcerpt: opts.IncludeExcerpt,
		includeRaw:     opts.IncludeRaw,
		maxFiles:       opts.MaxFiles,
		maxTotalBytes:  opts.MaxTotalBytes,
		maxAge:         opts.MaxAge,
	}, nil
}

// SanitizeHeaders extracts a safe subset of response headers without cookies or auth.
func SanitizeHeaders(h http.Header) map[string]string {
	if len(h) == 0 {
		return nil
	}
	allow := []string{
		"Content-Type",
		"X-Request-Id",
		"Request-Id",
		"Openai-Organization",
		"Openai-Processing-Ms",
		"Openai-Version",
		"Anthropic-Organization-Id",
		"Cf-Ray",
		"Server",
		"Date",
	}
	out := make(map[string]string)
	for _, k := range allow {
		if v := strings.TrimSpace(h.Get(k)); v != "" {
			out[k] = v
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// RedactSecrets masks common bearer tokens and API key patterns before persistence.
func RedactSecrets(s string) string {
	s = reSecretBearer.ReplaceAllString(s, `${1}[REDACTED]`)
	s = reSecretKey.ReplaceAllString(s, `[REDACTED_KEY]`)
	return s
}

// Write saves a forensics bundle atomically with 0600 permissions and enforces retention limits.
func (w *Writer) Write(rec Record, raw []byte) (string, error) {
	if w == nil {
		return "", nil
	}
	w.mu.Lock()
	defer w.mu.Unlock()

	if rec.UTC.IsZero() {
		rec.UTC = time.Now().UTC()
	}
	sum := sha256.Sum256(raw)
	rec.RawResponseSHA256 = hex.EncodeToString(sum[:])
	rec.RawResponseBytes = len(raw)

	if w.includeExcerpt && rec.MatchedExcerpt != "" {
		rec.MatchedExcerpt = RedactSecrets(rec.MatchedExcerpt)
		if len(rec.MatchedExcerpt) > 1024 {
			rec.MatchedExcerpt = rec.MatchedExcerpt[:1024]
		}
	} else {
		rec.MatchedExcerpt = ""
	}

	if w.includeRaw && len(raw) > 0 {
		slice := raw
		if len(slice) > defaultMaxStoredRaw {
			slice = slice[:defaultMaxStoredRaw]
			rec.Truncated = true
		}
		rec.RawResponse = RedactSecrets(string(slice))
		rec.RawRedacted = true
	} else {
		rec.RawResponse = ""
		rec.RawRedacted = true
	}

	w.pruneLocked(rec.UTC)

	safeID := sanitizeFilename(rec.EventID)
	if safeID == "" {
		safeID = rec.RawResponseSHA256[:16]
	}
	safeChan := sanitizeFilename(rec.Channel)
	if safeChan == "" {
		safeChan = "unknown"
	}
	name := rec.UTC.Format("20060102T150405Z") + "-" + safeChan + "-" + safeID + ".json"
	dest := filepath.Join(w.dir, name)
	tmp := dest + ".tmp"

	data, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		return "", err
	}
	if err := os.WriteFile(tmp, data, 0600); err != nil {
		return "", err
	}
	if err := os.Rename(tmp, dest); err != nil {
		_ = os.Remove(tmp)
		return "", err
	}
	return dest, nil
}

type storedFile struct {
	path    string
	size    int64
	modTime time.Time
}

func (w *Writer) pruneLocked(now time.Time) {
	entries, err := os.ReadDir(w.dir)
	if err != nil {
		return
	}
	var files []storedFile
	var totalBytes int64
	cutoff := now.Add(-w.maxAge)
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			continue
		}
		full := filepath.Join(w.dir, entry.Name())
		if info.ModTime().Before(cutoff) {
			_ = os.Remove(full)
			continue
		}
		files = append(files, storedFile{path: full, size: info.Size(), modTime: info.ModTime()})
		totalBytes += info.Size()
	}
	sort.Slice(files, func(i, j int) bool {
		if !files[i].modTime.Equal(files[j].modTime) {
			return files[i].modTime.Before(files[j].modTime)
		}
		return files[i].path < files[j].path
	})
	for len(files) >= w.maxFiles || totalBytes >= w.maxTotalBytes {
		if len(files) == 0 {
			break
		}
		_ = os.Remove(files[0].path)
		totalBytes -= files[0].size
		files = files[1:]
	}
}

func sanitizeFilename(s string) string {
	var b strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
		}
	}
	out := b.String()
	if len(out) > 48 {
		return out[:48]
	}
	return out
}
