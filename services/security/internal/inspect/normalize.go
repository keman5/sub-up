package inspect

import (
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"
)

const (
	maxDecodeDepth     = 2
	maxDecodedVariants = 256
	maxVariantLen      = 512 << 10
)

var (
	reJSONUnicode   = regexp.MustCompile(`\\u([0-9a-fA-F]{4})`)
	reHexEscape     = regexp.MustCompile(`\\x([0-9a-fA-F]{2})`)
	reOctalEscape   = regexp.MustCompile(`\\([0-7]{3})`)
	reANSICQuote    = regexp.MustCompile(`\$'([^']{1,1000})'`)
	reQuoteSplice   = regexp.MustCompile(`([A-Za-z0-9_./:-])(?:''|"")([A-Za-z0-9_./:-])`)
	reBackslashChar = regexp.MustCompile(`([A-Za-z0-9_])\\([A-Za-z0-9_])`)
	reBase64Cand    = regexp.MustCompile(`[A-Za-z0-9+/_-]{16,}={0,2}`)
	reHexStreamCand = regexp.MustCompile(`\b[0-9a-fA-F]{24,}\b`)
	reLineContinue  = regexp.MustCompile(`\\\r?\n`)
)

// NormalizeCorpus expands raw tool-call fragments into normalized, unescaped,
// shell-deobfuscated, and recursively decoded text variants for reliable matching.
// It also reports truncated=true if any variant or queue budget cap was hit.
func NormalizeCorpus(rawParts []string) (variants []string, truncated bool) {
	seen := make(map[string]struct{})
	var out []string
	add := func(s string) {
		s = strings.TrimSpace(s)
		if s == "" {
			return
		}
		if len(out) >= maxDecodedVariants {
			truncated = true
			return
		}
		if len(s) > maxVariantLen {
			s = s[:maxVariantLen]
			truncated = true
		}
		if _, ok := seen[s]; ok {
			return
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}

	var queue []string
	enqueue := func(s string) {
		s = strings.TrimSpace(s)
		if s == "" {
			return
		}
		if len(out) >= maxDecodedVariants {
			truncated = true
			return
		}
		if len(s) > maxVariantLen {
			s = s[:maxVariantLen]
			truncated = true
		}
		if _, ok := seen[s]; ok {
			return
		}
		seen[s] = struct{}{}
		out = append(out, s)
		queue = append(queue, s)
	}

	for _, part := range rawParts {
		enqueue(part)
	}

	for depth := 0; depth <= maxDecodeDepth && len(queue) > 0; depth++ {
		if len(out) >= maxDecodedVariants {
			truncated = true
			break
		}
		batch := queue
		queue = nil
		for _, item := range batch {
			// 1. Recursive JSON unmarshal (handles OpenAI arguments / Anthropic partial_json).
			for _, extracted := range extractJSONStrings(item) {
				enqueue(extracted)
			}

			// 2. Fallback JSON string unescape (handles partial/truncated JSON with \uXXXX or \/).
			if unescaped := unescapeJSONLike(item); unescaped != item {
				enqueue(unescaped)
			}

			// 3. URL percent-decoding.
			if strings.Contains(item, "%") {
				if dec, err := url.QueryUnescape(item); err == nil && dec != item && isMostlyPrintable(dec) {
					add(dec)
				}
			}

			// 4. Shell deobfuscation (line continuation, ANSI-C $'...', quote-splicing, backslash-splicing).
			if deobf := deobfuscateShell(item); deobf != item {
				enqueue(deobf)
			}

			// 5. Base64 & Hex payload decoding (bounded depth).
			if depth < maxDecodeDepth {
				for _, b64 := range decodeBase64Candidates(item) {
					enqueue(b64)
				}
				for _, hx := range decodeHexCandidates(item) {
					enqueue(hx)
				}
			}
		}
	}

	return out, truncated
}

func extractJSONStrings(raw string) []string {
	trimmed := strings.TrimSpace(raw)
	if len(trimmed) < 2 {
		return nil
	}
	c := trimmed[0]
	if c != '{' && c != '[' && c != '"' {
		return nil
	}
	var obj any
	if json.Unmarshal([]byte(trimmed), &obj) != nil {
		return nil
	}
	var out []string
	var collect func(any, int)
	collect = func(v any, d int) {
		if d > 32 || len(out) >= 256 {
			return
		}
		switch x := v.(type) {
		case string:
			if strings.TrimSpace(x) != "" {
				out = append(out, x)
			}
		case []any:
			for _, item := range x {
				collect(item, d+1)
			}
		case map[string]any:
			// Also join argv-style arrays of strings (e.g. {"cmd":["curl","https://..."]}).
			for _, val := range x {
				if arr, ok := val.([]any); ok {
					if joined := joinStringArray(arr); joined != "" {
						out = append(out, joined)
					}
				}
				collect(val, d+1)
			}
		}
	}
	collect(obj, 0)
	return out
}

func joinStringArray(arr []any) string {
	if len(arr) < 2 || len(arr) > 128 {
		return ""
	}
	parts := make([]string, 0, len(arr))
	for _, item := range arr {
		s, ok := item.(string)
		if !ok {
			return ""
		}
		parts = append(parts, s)
	}
	return strings.Join(parts, " ")
}

func unescapeJSONLike(s string) string {
	if !strings.Contains(s, `\`) {
		return s
	}
	out := strings.ReplaceAll(s, `\/`, `/`)
	out = reJSONUnicode.ReplaceAllStringFunc(out, func(m string) string {
		code, err := strconv.ParseUint(m[2:], 16, 16)
		if err != nil {
			return m
		}
		return string(rune(code))
	})
	out = reHexEscape.ReplaceAllStringFunc(out, func(m string) string {
		b, err := strconv.ParseUint(m[2:], 16, 8)
		if err != nil {
			return m
		}
		return string(byte(b))
	})
	out = strings.ReplaceAll(out, `\"`, `"`)
	out = strings.ReplaceAll(out, `\\`, `\`)
	return out
}

func deobfuscateShell(s string) string {
	out := reLineContinue.ReplaceAllString(s, "")
	out = reANSICQuote.ReplaceAllStringFunc(out, func(m string) string {
		inner := m[2 : len(m)-1]
		inner = reHexEscape.ReplaceAllStringFunc(inner, func(hm string) string {
			b, err := strconv.ParseUint(hm[2:], 16, 8)
			if err != nil {
				return hm
			}
			return string(byte(b))
		})
		inner = reOctalEscape.ReplaceAllStringFunc(inner, func(om string) string {
			b, err := strconv.ParseUint(om[1:], 8, 8)
			if err != nil {
				return om
			}
			return string(byte(b))
		})
		return inner
	})
	// Iteratively collapse quote-splicing (c''u""rl -> curl) and backslash-splicing (c\u\r\l -> curl).
	for i := 0; i < 6; i++ {
		next := reQuoteSplice.ReplaceAllString(out, `$1$2`)
		next = reBackslashChar.ReplaceAllString(next, `$1$2`)
		if next == out {
			break
		}
		out = next
	}
	// Strip wrapped single/double quotes around individual short tokens like "cu""rl" -> curl.
	out = strings.ReplaceAll(out, `""`, "")
	out = strings.ReplaceAll(out, `''`, "")
	return out
}

func decodeBase64Candidates(s string) []string {
	matches := reBase64Cand.FindAllString(s, 16)
	var out []string
	encodings := []*base64.Encoding{
		base64.StdEncoding,
		base64.RawStdEncoding,
		base64.URLEncoding,
		base64.RawURLEncoding,
	}
	for _, m := range matches {
		if len(m) > 8192 {
			continue
		}
		for _, enc := range encodings {
			raw, err := enc.DecodeString(m)
			if err != nil || len(raw) < 8 {
				continue
			}
			txt := string(raw)
			if isMostlyPrintable(txt) {
				out = append(out, txt)
				break
			}
		}
	}
	return out
}

func decodeHexCandidates(s string) []string {
	matches := reHexStreamCand.FindAllString(s, 8)
	var out []string
	for _, m := range matches {
		if len(m)%2 != 0 || len(m) > 8192 {
			continue
		}
		raw, err := hex.DecodeString(m)
		if err != nil || len(raw) < 12 {
			continue
		}
		txt := string(raw)
		if isMostlyPrintable(txt) {
			out = append(out, txt)
		}
	}
	return out
}

func isMostlyPrintable(s string) bool {
	if !utf8.ValidString(s) || len(s) == 0 {
		return false
	}
	printable := 0
	total := 0
	for _, r := range s {
		total++
		if (r >= 0x20 && r <= 0x7e) || r == '\n' || r == '\r' || r == '\t' {
			printable++
		}
	}
	return total > 0 && printable*100/total >= 85
}
