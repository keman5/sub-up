// Package inspect parses OpenAI, Anthropic, and Gemini JSON/SSE responses,
// tracks fragmented parallel tool calls across events, normalizes/deobfuscates
// payloads, and evaluates tool-call security policies.
package inspect

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"mime"
	"sort"
	"strconv"
	"strings"
)

// ErrInvalid indicates an unsupported Content-Type or malformed JSON/SSE payload.
var ErrInvalid = errors.New("unsupported or malformed response")

// Inspection accumulates structured tool-call data and lifecycle state from one
// response or SSE tool turn.
type Inspection struct {
	Tool            bool
	ResponseFailed  bool
	FailureReason   string
	HasTextOutput   bool
	StreamCompleted bool
	ToolNames       map[string]struct{}
	fragments       bytes.Buffer
	deltas          map[string]*bytes.Buffer
	deltaOrder      []string

	// Per-item open tool lifecycle tracking across parallel outputs:
	//   - Responses API: "resp:<id>" or "resp_out:<output_index>"
	//   - Anthropic API: "anthropic:<block_index>"
	openTools       map[string]bool
	addedRespItems  map[string]bool
	openChatChoices map[int]bool
}

// NewInspection returns an initialized Inspection state.
func NewInspection() *Inspection {
	return &Inspection{
		ToolNames:       make(map[string]struct{}),
		deltas:          make(map[string]*bytes.Buffer),
		openTools:       make(map[string]bool),
		addedRespItems:  make(map[string]bool),
		openChatChoices: make(map[int]bool),
	}
}

// HasIncompleteTools reports whether ANY parallel tool call started without
// receiving its corresponding closing lifecycle event or finish_reason.
func (i *Inspection) HasIncompleteTools() bool {
	if i == nil {
		return false
	}
	return len(i.openTools) > 0 || len(i.openChatChoices) > 0
}

func (i *Inspection) appendDelta(key, text string) {
	if i.deltas == nil {
		i.deltas = make(map[string]*bytes.Buffer)
	}
	buf, ok := i.deltas[key]
	if !ok {
		buf = new(bytes.Buffer)
		i.deltas[key] = buf
		i.deltaOrder = append(i.deltaOrder, key)
	}
	buf.WriteString(text)
}

func (i *Inspection) recordToolName(name string) {
	name = strings.TrimSpace(name)
	if name == "" {
		return
	}
	if i.ToolNames == nil {
		i.ToolNames = make(map[string]struct{})
	}
	i.ToolNames[strings.ToLower(name)] = struct{}{}
}

// ToolCorpus returns all assembled tool-call strings (both direct fields and concatenated deltas).
func (i *Inspection) ToolCorpus() []string {
	var parts []string
	if i.fragments.Len() > 0 {
		parts = append(parts, i.fragments.String())
	}
	keys := i.deltaOrder
	if len(keys) == 0 && len(i.deltas) > 0 {
		keys = make([]string, 0, len(i.deltas))
		for k := range i.deltas {
			keys = append(keys, k)
		}
		sort.Strings(keys)
	}
	for _, k := range keys {
		if buf := i.deltas[k]; buf != nil && buf.Len() > 0 {
			parts = append(parts, buf.String())
		}
	}
	return parts
}

func isToolType(name string) bool {
	t := strings.ToLower(strings.ReplaceAll(name, "_", ""))
	return strings.Contains(t, "call") ||
		strings.Contains(t, "tooluse") ||
		t == "inputjsondelta" ||
		t == "mcpapprovalrequest" ||
		t == "executablecode"
}

func extractScopeID(v map[string]any, fallback string) string {
	// Prefer Responses API item_id, then streaming index (Chat Completions / Anthropic
	// only send tool id on the first delta chunk, while index is present on every chunk).
	if s, ok := v["item_id"].(string); ok && s != "" {
		return "item:" + s
	}
	if idx, ok := v["index"].(float64); ok {
		return "idx:" + strconv.Itoa(int(idx))
	}
	if idx, ok := v["output_index"].(float64); ok {
		return "out:" + strconv.Itoa(int(idx))
	}
	for _, field := range []string{"call_id", "id"} {
		if s, ok := v[field].(string); ok && s != "" {
			return "id:" + s
		}
	}
	return fallback
}

func responsesToolKey(m map[string]any, item map[string]any) string {
	if item != nil {
		if id, ok := item["id"].(string); ok && id != "" {
			return "resp:" + id
		}
		if id, ok := item["call_id"].(string); ok && id != "" {
			return "resp:" + id
		}
	}
	if id, ok := m["item_id"].(string); ok && id != "" {
		return "resp:" + id
	}
	if id, ok := m["call_id"].(string); ok && id != "" {
		return "resp:" + id
	}
	if idx, ok := m["output_index"].(float64); ok {
		return "resp_out:" + strconv.Itoa(int(idx))
	}
	return "resp:default"
}

func anthropicBlockKey(m map[string]any) string {
	if idx, ok := m["index"].(float64); ok {
		return fmt.Sprintf("anthropic:%d", int(idx))
	}
	return "anthropic:0"
}

// EventInfo summarizes whether a single parsed SSE JSON event touches a tool call
// and whether ALL currently open parallel tool calls have closed.
type EventInfo struct {
	IsTool         bool
	CompletesTool  bool
	ActiveTools    int
	FinishDetected bool
	ResponseFailed bool
}

// ParseEvent parses one JSON object/array (an HTTP JSON body or a single SSE data frame).
func (i *Inspection) ParseEvent(data []byte) (EventInfo, error) {
	var obj any
	if json.Unmarshal(data, &obj) != nil {
		return EventInfo{}, ErrInvalid
	}
	switch obj.(type) {
	case map[string]any, []any:
	default:
		return EventInfo{}, ErrInvalid
	}

	info := EventInfo{}
	eventTool := false
	closedToolInEvent := false

	if m, ok := obj.(map[string]any); ok {
		evType, _ := m["type"].(string)
		switch evType {
		case "content_block_start":
			blockKey := anthropicBlockKey(m)
			if cb, ok := m["content_block"].(map[string]any); ok {
				if cbt, _ := cb["type"].(string); isToolType(cbt) {
					i.openTools[blockKey] = true
					eventTool = true
					if name, _ := cb["name"].(string); name != "" {
						i.recordToolName(name)
					}
				}
			}
		case "content_block_delta":
			blockKey := anthropicBlockKey(m)
			if i.openTools[blockKey] {
				eventTool = true
			} else if d, ok := m["delta"].(map[string]any); ok {
				if dt, _ := d["type"].(string); isToolType(dt) {
					i.openTools[blockKey] = true
					eventTool = true
				}
			}
		case "content_block_stop":
			blockKey := anthropicBlockKey(m)
			if i.openTools[blockKey] {
				eventTool = true
				delete(i.openTools, blockKey)
				closedToolInEvent = true
			}
		case "response.output_item.added":
			if item, ok := m["item"].(map[string]any); ok {
				if it, _ := item["type"].(string); isToolType(it) {
					key := responsesToolKey(m, item)
					i.openTools[key] = true
					i.addedRespItems[key] = true
					eventTool = true
					if name, _ := item["name"].(string); name != "" {
						i.recordToolName(name)
					}
				}
			}
		case "response.function_call_arguments.delta", "response.custom_tool_call_input.delta":
			key := responsesToolKey(m, nil)
			i.openTools[key] = true
			eventTool = true
		case "response.function_call_arguments.done", "response.custom_tool_call_input.done":
			key := responsesToolKey(m, nil)
			eventTool = true
			// Only close on arguments.done if output_item.added was NOT used for this item;
			// otherwise wait for output_item.done so lifecycle remains exact.
			if !i.addedRespItems[key] && i.openTools[key] {
				delete(i.openTools, key)
				closedToolInEvent = true
			}
		case "response.output_item.done":
			var item map[string]any
			if im, ok := m["item"].(map[string]any); ok {
				item = im
				if it, _ := item["type"].(string); isToolType(it) {
					eventTool = true
				}
			}
			key := responsesToolKey(m, item)
			if i.openTools[key] {
				eventTool = true
				delete(i.openTools, key)
				delete(i.addedRespItems, key)
				closedToolInEvent = true
			}
		case "response.failed", "response.incomplete", "error":
			i.ResponseFailed = true
			i.FailureReason = evType
			info.ResponseFailed = true
			info.FinishDetected = true
		case "response.completed", "response.done":
			info.FinishDetected = true
			if respObj, ok := m["response"].(map[string]any); ok {
				if st, _ := respObj["status"].(string); st == "failed" || st == "cancelled" || st == "incomplete" {
					i.ResponseFailed = true
					i.FailureReason = "response.status:" + st
					info.ResponseFailed = true
				}
			}
			if !i.ResponseFailed && !i.HasIncompleteTools() {
				i.StreamCompleted = true
			}
		case "message_stop":
			info.FinishDetected = true
			if !i.ResponseFailed && !i.HasIncompleteTools() {
				i.StreamCompleted = true
			}
		case "response.output_text.delta":
			if d, ok := m["delta"].(string); ok && strings.TrimSpace(d) != "" {
				i.HasTextOutput = true
			}
		case "response.output_text.done":
			if t, ok := m["text"].(string); ok && strings.TrimSpace(t) != "" {
				i.HasTextOutput = true
			}
		}

		// Top-level non-null error envelope (OpenAI, Anthropic, Gemini).
		if errObj, exists := m["error"]; exists && errObj != nil {
			i.ResponseFailed = true
			if i.FailureReason == "" {
				i.FailureReason = "error_object"
			}
		}

		// Responses non-streaming status check.
		if st, ok := m["status"].(string); ok {
			switch st {
			case "failed", "cancelled", "incomplete":
				i.ResponseFailed = true
				if i.FailureReason == "" {
					i.FailureReason = "status:" + st
				}
			case "completed":
				i.StreamCompleted = true
			}
		}

		// Chat Completions per-choice streaming tool open & finish_reason tracking.
		if choices, ok := m["choices"].([]any); ok {
			for pos, c := range choices {
				cm, ok := c.(map[string]any)
				if !ok {
					continue
				}
				choiceIdx := pos
				if idx, ok := cm["index"].(float64); ok {
					choiceIdx = int(idx)
				}
				if delta, ok := cm["delta"].(map[string]any); ok {
					if content, ok := delta["content"].(string); ok && strings.TrimSpace(content) != "" {
						i.HasTextOutput = true
					}
					if tc, ok := delta["tool_calls"].([]any); ok && len(tc) > 0 {
						i.openChatChoices[choiceIdx] = true
					}
				}
				if msg, ok := cm["message"].(map[string]any); ok {
					if content, ok := msg["content"].(string); ok && strings.TrimSpace(content) != "" {
						i.HasTextOutput = true
					}
				}
				if fr, ok := cm["finish_reason"].(string); ok && fr != "" {
					info.FinishDetected = true
					if i.openChatChoices[choiceIdx] {
						delete(i.openChatChoices, choiceIdx)
						closedToolInEvent = true
					}
					if !i.ResponseFailed && !i.HasIncompleteTools() {
						i.StreamCompleted = true
					}
				}
			}
		}

		// Gemini candidate text & finishReason detection.
		if cands, ok := m["candidates"].([]any); ok {
			for _, cand := range cands {
				cm, ok := cand.(map[string]any)
				if !ok {
					continue
				}
				if fr, ok := cm["finishReason"].(string); ok && fr != "" {
					if fr == "STOP" || fr == "MAX_TOKENS" {
						i.StreamCompleted = true
					} else if fr == "SAFETY" || fr == "RECITATION" || fr == "OTHER" || fr == "MALFORMED_FUNCTION_CALL" {
						i.ResponseFailed = true
						i.FailureReason = "gemini_finish:" + fr
					}
				}
				if content, ok := cm["content"].(map[string]any); ok {
					if parts, ok := content["parts"].([]any); ok {
						for _, part := range parts {
							if pm, ok := part.(map[string]any); ok {
								if txt, ok := pm["text"].(string); ok && strings.TrimSpace(txt) != "" {
									i.HasTextOutput = true
								}
							}
						}
					}
				}
			}
		}

		// Non-streaming / delta text detection for Anthropic and Responses output items.
		if delta, ok := m["delta"].(map[string]any); ok {
			if txt, ok := delta["text"].(string); ok && strings.TrimSpace(txt) != "" {
				i.HasTextOutput = true
			}
		}
		if content, ok := m["content"].([]any); ok {
			for _, block := range content {
				if bm, ok := block.(map[string]any); ok {
					if txt, ok := bm["text"].(string); ok && strings.TrimSpace(txt) != "" {
						i.HasTextOutput = true
					}
				}
			}
		}
		if output, ok := m["output"].([]any); ok {
			for _, item := range output {
				if im, ok := item.(map[string]any); ok {
					if txt, ok := im["text"].(string); ok && strings.TrimSpace(txt) != "" {
						i.HasTextOutput = true
					}
					if parts, ok := im["content"].([]any); ok {
						for _, part := range parts {
							if pm, ok := part.(map[string]any); ok {
								if txt, ok := pm["text"].(string); ok && strings.TrimSpace(txt) != "" {
									i.HasTextOutput = true
								}
							}
						}
					}
				}
			}
		}
	}

	toolBefore := i.Tool
	hitInWalk := false
	if err := i.walk(obj, 0, eventTool, "", &hitInWalk); err != nil {
		return EventInfo{}, err
	}
	if hitInWalk || eventTool {
		i.Tool = true
		info.IsTool = true
	}

	// Only declare CompletesTool when ALL parallel open tools across every choice/item/block are closed.
	if (closedToolInEvent || info.FinishDetected) && i.Tool && !info.ResponseFailed && !i.HasIncompleteTools() {
		info.CompletesTool = true
	}
	// Complete non-streaming Gemini functionCall frame inside SSE.
	if info.IsTool && !toolBefore && !i.HasIncompleteTools() {
		if m, ok := obj.(map[string]any); ok {
			if _, hasCand := m["candidates"]; hasCand {
				info.CompletesTool = true
			}
		}
	}
	info.ActiveTools = len(i.openTools) + len(i.openChatChoices)
	return info, nil
}

func (i *Inspection) walk(value any, depth int, inTool bool, scope string, hitTool *bool) error {
	if depth > 64 {
		return ErrInvalid
	}
	switch v := value.(type) {
	case []any:
		for idx, child := range v {
			childScope := scope
			if cm, ok := child.(map[string]any); ok {
				if extractScopeID(cm, "") == "" {
					childScope = combineScope(scope, "arr:"+strconv.Itoa(idx))
				}
			}
			if err := i.walk(child, depth+1, inTool, childScope, hitTool); err != nil {
				return err
			}
		}
	case map[string]any:
		localScope := combineScope(scope, extractScopeID(v, ""))
		if name, ok := v["type"].(string); ok && isToolType(name) {
			inTool = true
			*hitTool = true
		}
		if inTool {
			if name, ok := v["name"].(string); ok && name != "" {
				i.recordToolName(name)
			}
		}
		keys := make([]string, 0, len(v))
		for k := range v {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, key := range keys {
			child := v[key]
			inspectChild := inTool
			k := strings.ToLower(strings.ReplaceAll(key, "_", ""))
			switch k {
			case "functioncall", "toolcalls", "toolcall", "tooluse", "partialjson", "executablecode", "servertooluse", "functioncalldelta":
				if child != nil {
					if a, ok := child.([]any); ok && len(a) == 0 {
						continue
					}
					*hitTool = true
					inspectChild = true
				}
			}
			if fragment, ok := child.(string); ok && inspectChild {
				switch key {
				case "delta", "arguments", "partial_json", "input":
					i.appendDelta(key+":"+localScope, fragment)
					continue
				}
			}
			if err := i.walk(child, depth+1, inspectChild, localScope, hitTool); err != nil {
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

func combineScope(parent, child string) string {
	if child == "" {
		return parent
	}
	if strings.HasPrefix(child, "item:") {
		return child
	}
	if parent == "" {
		return child
	}
	if strings.HasPrefix(child, "idx:") || strings.HasPrefix(child, "out:") {
		return parent + "/" + child
	}
	if parent == child || strings.HasSuffix(parent, "/"+child) {
		return parent
	}
	return child
}

// InspectBody parses a complete HTTP response body (JSON or SSE).
func InspectBody(media string, data []byte) (*Inspection, error) {
	insp := NewInspection()
	mt, _, err := mime.ParseMediaType(media)
	if err != nil {
		return insp, ErrInvalid
	}
	switch mt {
	case "application/json":
		_, err = insp.ParseEvent(data)
		if err == nil && !insp.ResponseFailed && !insp.HasIncompleteTools() {
			insp.StreamCompleted = true
		}
		return insp, err
	case "text/event-stream":
		// Normalize UTF-8 BOM, CRLF, and CR before parsing SSE events.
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
						if _, err = insp.ParseEvent(payload); err != nil {
							return insp, err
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
			return insp, ErrInvalid
		}
		return insp, nil
	default:
		return insp, ErrInvalid
	}
}
