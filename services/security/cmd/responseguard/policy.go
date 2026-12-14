package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"mime"
	"os"
	"strings"
	"sync"
	"time"
)

var invalid = errors.New("unsupported or malformed response")

// Inspect the entire envelope, including nested output items and fragmented
// argument events. Only structured tool fields trigger the tool policy.
type inspection struct {
	tool      bool
	fragments bytes.Buffer
	deltas    map[string]*bytes.Buffer
}

func (i *inspection) appendDelta(id string, text string) {
	if i.deltas == nil {
		i.deltas = make(map[string]*bytes.Buffer)
	}
	if i.deltas[id] == nil {
		i.deltas[id] = new(bytes.Buffer)
	}
	i.deltas[id].WriteString(text)
}

func (i *inspection) match(indicators []string) string {
	if len(indicators) == 0 {
		return ""
	}
	for _, delta := range i.deltas {
		i.fragments.WriteByte('\n')
		i.fragments.Write(delta.Bytes())
	}
	text := strings.ToLower(i.fragments.String())
	for _, indicator := range indicators {
		if strings.Contains(text, indicator) {
			return indicator
		}
	}
	return ""
}

func isToolType(name string) bool {
	t := strings.ToLower(strings.ReplaceAll(name, "_", ""))
	return strings.Contains(t, "call") || strings.Contains(t, "tooluse") || t == "inputjsondelta" || t == "mcpapprovalrequest"
}

func (i *inspection) walk(value any, depth int, inTool bool) error {
	if depth > 64 {
		return invalid
	}
	switch v := value.(type) {
	case []any:
		for _, child := range v {
			if err := i.walk(child, depth+1, inTool); err != nil {
				return err
			}
		}
	case map[string]any:
		if name, ok := v["type"].(string); ok && isToolType(name) {
			inTool = true
			i.tool = true
		}
		for key, child := range v {
			inspectChild := inTool
			k := strings.ToLower(strings.ReplaceAll(key, "_", ""))
			switch k {
			case "functioncall", "toolcalls", "toolcall", "tooluse", "partialjson", "executablecode", "servertooluse", "functioncalldelta":
				if child != nil {
					if a, ok := child.([]any); ok && len(a) == 0 {
						continue
					}
					i.tool = true
					inspectChild = true
				}
			}
			if fragment, ok := child.(string); ok && inspectChild {
				switch key {
				case "delta", "arguments", "partial_json", "input":
					id, _ := v["item_id"].(string)
					i.appendDelta(key+":"+id, fragment)
				}
			}
			if err := i.walk(child, depth+1, inspectChild); err != nil {
				return err
			}
		}
	case string:
		if !inTool {
			return nil
		}
		i.fragments.WriteByte('\n')
		i.fragments.WriteString(v)
	}
	return nil
}

func (i *inspection) parse(data []byte) error {
	var obj any
	if json.Unmarshal(data, &obj) != nil {
		return invalid
	}
	switch obj.(type) {
	case map[string]any, []any:
		return i.walk(obj, 0, false)
	}
	return invalid
}

func inspect(media string, data []byte) (inspection, error) {
	var i inspection
	mt, _, err := mime.ParseMediaType(media)
	if err != nil {
		return i, invalid
	}
	switch mt {
	case "application/json":
		err = i.parse(data)
	case "text/event-stream":
		// Normalize CRLF, CR, and multiline SSE data before parsing each event.
		data = bytes.TrimPrefix(data, []byte{0xef, 0xbb, 0xbf})
		data = bytes.ReplaceAll(data, []byte("\r\n"), []byte("\n"))
		data = bytes.ReplaceAll(data, []byte("\r"), []byte("\n"))
		var payload []byte
		seen := false
		for len(data) > 0 {
			var line []byte
			line, data, _ = bytes.Cut(data, []byte("\n"))
			if len(line) == 0 {
				if len(payload) > 0 {
					if !bytes.Equal(bytes.TrimSpace(payload), []byte("[DONE]")) {
						if err = i.parse(payload); err != nil {
							return i, err
						}
						seen = true
					}
					payload = nil
				}
				continue
			}
			key, val, _ := bytes.Cut(line, []byte(":"))
			if bytes.Equal(key, []byte("data")) {
				payload = append(payload, bytes.TrimPrefix(val, []byte(" "))...)
				payload = append(payload, '\n')
			}
		}
		if !seen || len(payload) > 0 {
			return i, invalid
		}
	default:
		return i, invalid
	}
	return i, err
}

type breaker struct {
	mu   sync.Mutex
	path string
	last [32]byte
	at   time.Time
	open bool
}

func (b *breaker) blocked() bool { b.mu.Lock(); defer b.mu.Unlock(); return b.open }

// Only two distinct confirmed indicators can trip this channel. An ordinary
// tool request, malformed response, or a retry never trips the breaker.
func (b *breaker) hit(indicator string, now time.Time) (bool, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.open {
		return false, nil
	}
	hash := sha256.Sum256([]byte(indicator))
	if b.at.IsZero() || now.Sub(b.at) > 5*time.Minute {
		b.at = now
		b.last = hash
		return false, nil
	}
	if b.last == hash {
		return false, nil
	}
	b.open = true
	return true, os.WriteFile(b.path, []byte(now.UTC().Format(time.RFC3339)), 0600)
}
