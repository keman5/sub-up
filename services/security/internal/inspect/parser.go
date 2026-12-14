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

	// Deduplicated security corpus storage (individual strings, snapshots, and deltas)
	// so repeated lifecycle snapshots of a 20+ KB tool call never multiply memory/size.
	fragments    []string
	seenFrag     map[string]struct{}
	deltas       map[string]*bytes.Buffer
	deltaOrder   []string
	seenSnapshot map[string]struct{}

	// Protocol-specific JSON argument tracking for strict completeness validation:
	//   - jsonArgStreams: true incremental JSON string deltas (concatenated per tool call)
	//   - jsonArgSnapshots: complete single-shot JSON argument strings (never concatenated)
	jsonArgStreams   map[string]*bytes.Buffer
	jsonArgSnapshots []string

	// Per-item open tool lifecycle tracking across parallel outputs:
	//   - Responses API: "resp:<id>" or "resp_out:<output_index>"
	//   - Anthropic API: "anthropic:<block_index>"
	openTools       map[string]bool
	addedRespItems  map[string]bool
	openChatChoices map[int]bool
	chatChoiceTool  map[int]bool
	anthropicActive bool // remains set until message_stop, even after the last content block
	truncatedByCap  bool
}

// NewInspection returns an initialized Inspection state.
func NewInspection() *Inspection {
	return &Inspection{
		ToolNames:       make(map[string]struct{}),
		seenFrag:        make(map[string]struct{}),
		deltas:          make(map[string]*bytes.Buffer),
		seenSnapshot:    make(map[string]struct{}),
		jsonArgStreams:  make(map[string]*bytes.Buffer),
		openTools:       make(map[string]bool),
		addedRespItems:  make(map[string]bool),
		openChatChoices: make(map[int]bool),
		chatChoiceTool:  make(map[int]bool),
	}
}

// HasIncompleteTools reports whether ANY parallel tool call started without
// receiving its corresponding closing lifecycle event, stopped due to output
// token limits (length / max_tokens / incomplete), or assembled malformed JSON.
func (i *Inspection) HasIncompleteTools() bool {
	if i == nil {
		return false
	}
	if i.anthropicActive || len(i.openTools) > 0 || len(i.openChatChoices) > 0 {
		return true
	}
	if i.Tool && i.truncatedByCap {
		return true
	}
	return i.hasMalformedToolJSON()
}

// hasMalformedToolJSON validates ONLY protocol-level JSON argument streams and
// single-shot JSON argument snapshots (never user-defined business fields inside
// parsed objects like Anthropic tool_use.input or Gemini functionCall.args).
func (i *Inspection) hasMalformedToolJSON() bool {
	for _, buf := range i.jsonArgStreams {
		if buf == nil {
			continue
		}
		trimmed := bytes.TrimSpace(buf.Bytes())
		if len(trimmed) == 0 {
			continue
		}
		if !json.Valid(trimmed) {
			return true
		}
	}
	for _, snap := range i.jsonArgSnapshots {
		trimmed := strings.TrimSpace(snap)
		if trimmed == "" {
			continue
		}
		if !json.Valid([]byte(trimmed)) {
			return true
		}
	}
	return false
}

func (i *Inspection) addFragment(s string) {
	s = strings.TrimSpace(s)
	if s == "" {
		return
	}
	if i.seenFrag == nil {
		i.seenFrag = make(map[string]struct{})
	}
	if _, dup := i.seenFrag[s]; dup {
		return
	}
	i.seenFrag[s] = struct{}{}
	i.fragments = append(i.fragments, s)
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

func (i *Inspection) appendJSONArgStream(key, fragment string) {
	if i.jsonArgStreams == nil {
		i.jsonArgStreams = make(map[string]*bytes.Buffer)
	}
	buf, ok := i.jsonArgStreams[key]
	if !ok {
		buf = new(bytes.Buffer)
		i.jsonArgStreams[key] = buf
	}
	buf.WriteString(fragment)
	i.appendDelta("jsonstream:"+key, fragment)
}

func (i *Inspection) addJSONArgSnapshot(args string) {
	trimmed := strings.TrimSpace(args)
	if trimmed == "" {
		return
	}
	if i.seenSnapshot == nil {
		i.seenSnapshot = make(map[string]struct{})
	}
	if _, dup := i.seenSnapshot[trimmed]; dup {
		return
	}
	i.seenSnapshot[trimmed] = struct{}{}
	i.jsonArgSnapshots = append(i.jsonArgSnapshots, trimmed)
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

// ToolCorpus returns deduplicated tool-call strings: standalone JSON snapshots,
// assembled streaming deltas, and individual direct string fields.
func (i *Inspection) ToolCorpus() []string {
	var parts []string
	seen := make(map[string]struct{})
	add := func(s string) {
		s = strings.TrimSpace(s)
		if s == "" {
			return
		}
		if _, dup := seen[s]; dup {
			return
		}
		seen[s] = struct{}{}
		parts = append(parts, s)
	}
	for _, snap := range i.jsonArgSnapshots {
		add(snap)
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
			add(buf.String())
		}
	}
	for _, frag := range i.fragments {
		add(frag)
	}
	return parts
}

// isToolType identifies executable client/code tool call types while explicitly
// excluding non-executable media generation items (e.g. OpenAI Responses
// image_generation_call, which carries large base64 PNG pixels).
func isToolType(name string) bool {
	t := strings.ToLower(strings.ReplaceAll(name, "_", ""))
	if strings.Contains(t, "imagegeneration") || strings.Contains(t, "partialimage") {
		return false
	}
	return strings.Contains(t, "call") ||
		strings.Contains(t, "tooluse") ||
		t == "inputjsondelta" ||
		t == "mcpapprovalrequest" ||
		t == "executablecode"
}

func extractScopeID(v map[string]any, fallback string) string {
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
	HasImage       bool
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
		// --- Anthropic Messages SSE events ---
		case "content_block_start":
			blockKey := anthropicBlockKey(m)
			if cb, ok := m["content_block"].(map[string]any); ok {
				if cbt, _ := cb["type"].(string); isToolType(cbt) {
					i.openTools[blockKey] = true
					i.anthropicActive = true
					eventTool = true
					if name, _ := cb["name"].(string); name != "" {
						i.recordToolName(name)
					}
				}
			}
		case "content_block_delta":
			blockKey := anthropicBlockKey(m)
			if d, ok := m["delta"].(map[string]any); ok {
				dt, _ := d["type"].(string)
				if dt == "input_json_delta" || i.openTools[blockKey] {
					i.openTools[blockKey] = true
					i.anthropicActive = true
					eventTool = true
					if pj, ok := d["partial_json"].(string); ok {
						i.appendJSONArgStream(blockKey, pj)
					}
				}
			} else if i.openTools[blockKey] {
				eventTool = true
			}
		case "content_block_stop":
			blockKey := anthropicBlockKey(m)
			if i.openTools[blockKey] {
				eventTool = true
				delete(i.openTools, blockKey)
				// Wait for message_delta / message_stop before releasing Anthropic tool blocks
				// so tool-buffer and buffer-all observe the exact same stop_reason (e.g. max_tokens).
			}
		case "message_delta":
			if d, ok := m["delta"].(map[string]any); ok {
				sr, _ := d["stop_reason"].(string)
				if sr == "max_tokens" {
					i.truncatedByCap = true
				}
				// pause_turn is a normal Anthropic server-tool continuation pause, NOT a truncation error.
				eventTool = i.anthropicActive
			}
		case "message_stop":
			info.FinishDetected = true
			if i.anthropicActive {
				eventTool = true
				i.anthropicActive = false
				if len(i.openTools) == 0 && !i.truncatedByCap {
					closedToolInEvent = true
				}
			}
			if !i.ResponseFailed && !i.HasIncompleteTools() {
				i.StreamCompleted = true
			}

		// --- OpenAI Responses SSE events ---
		case "response.image_generation_call.partial_image":
			image, _ := m["partial_image_b64"].(string)
			info.HasImage = image != ""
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
		case "response.function_call_arguments.delta":
			key := responsesToolKey(m, nil)
			i.openTools[key] = true
			eventTool = true
			if d, ok := m["delta"].(string); ok {
				i.appendJSONArgStream(key, d)
			}
		case "response.custom_tool_call_input.delta":
			key := responsesToolKey(m, nil)
			i.openTools[key] = true
			eventTool = true
			if d, ok := m["delta"].(string); ok {
				i.appendDelta("custom:"+key, d)
			}
		case "response.function_call_arguments.done":
			key := responsesToolKey(m, nil)
			eventTool = true
			if args, ok := m["arguments"].(string); ok {
				i.addJSONArgSnapshot(args)
			}
			if !i.addedRespItems[key] && i.openTools[key] {
				delete(i.openTools, key)
				closedToolInEvent = true
			}
		case "response.custom_tool_call_input.done":
			key := responsesToolKey(m, nil)
			eventTool = true
			if !i.addedRespItems[key] && i.openTools[key] {
				delete(i.openTools, key)
				closedToolInEvent = true
			}
		case "response.output_item.done":
			var item map[string]any
			if im, ok := m["item"].(map[string]any); ok {
				item = im
				info.HasImage = isImageResult(item)
				it, _ := item["type"].(string)
				if isToolType(it) {
					eventTool = true
					if strings.EqualFold(it, "function_call") {
						if args, ok := item["arguments"].(string); ok {
							i.addJSONArgSnapshot(args)
						}
					}
					if st, _ := item["status"].(string); st == "incomplete" || st == "failed" {
						i.truncatedByCap = true
					}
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
			if evType == "response.incomplete" {
				i.truncatedByCap = true
			}
			info.ResponseFailed = true
			info.FinishDetected = true
		case "response.completed", "response.done":
			info.FinishDetected = true
			if respObj, ok := m["response"].(map[string]any); ok {
				if st, _ := respObj["status"].(string); st == "failed" || st == "cancelled" || st == "incomplete" {
					i.ResponseFailed = true
					i.FailureReason = "response.status:" + st
					info.ResponseFailed = true
					if st == "incomplete" {
						i.truncatedByCap = true
					}
				}
				info.HasImage = i.recordResponsesOutputSnapshots(respObj)
			}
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

		// Non-streaming Anthropic stop_reason truncation check (pause_turn is valid, only max_tokens truncates).
		if sr, ok := m["stop_reason"].(string); ok && sr == "max_tokens" {
			i.truncatedByCap = true
		}

		// Non-streaming Responses status & output snapshots.
		if st, ok := m["status"].(string); ok {
			switch st {
			case "failed", "cancelled", "incomplete":
				i.ResponseFailed = true
				if st == "incomplete" {
					i.truncatedByCap = true
				}
				if i.FailureReason == "" {
					i.FailureReason = "status:" + st
				}
			case "completed":
				i.StreamCompleted = true
			}
		}
		if i.recordResponsesOutputSnapshots(m) {
			info.HasImage = true
		}

		// --- OpenAI Chat Completions (streaming deltas & non-streaming messages) ---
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
						i.chatChoiceTool[choiceIdx] = true
						for tPos, rawTC := range tc {
							tcm, ok := rawTC.(map[string]any)
							if !ok {
								continue
							}
							tIdx := tPos
							if idx, ok := tcm["index"].(float64); ok {
								tIdx = int(idx)
							}
							if fn, ok := tcm["function"].(map[string]any); ok {
								if args, ok := fn["arguments"].(string); ok {
									i.appendJSONArgStream(fmt.Sprintf("chat:%d:%d", choiceIdx, tIdx), args)
								}
							}
						}
					}
					if fc, ok := delta["function_call"].(map[string]any); ok {
						i.openChatChoices[choiceIdx] = true
						i.chatChoiceTool[choiceIdx] = true
						if args, ok := fc["arguments"].(string); ok {
							i.appendJSONArgStream(fmt.Sprintf("chatfn:%d", choiceIdx), args)
						}
					}
				}
				if msg, ok := cm["message"].(map[string]any); ok {
					if content, ok := msg["content"].(string); ok && strings.TrimSpace(content) != "" {
						i.HasTextOutput = true
					}
					if tc, ok := msg["tool_calls"].([]any); ok && len(tc) > 0 {
						i.chatChoiceTool[choiceIdx] = true
						for _, rawTC := range tc {
							tcm, ok := rawTC.(map[string]any)
							if !ok {
								continue
							}
							if fn, ok := tcm["function"].(map[string]any); ok {
								if args, ok := fn["arguments"].(string); ok {
									i.addJSONArgSnapshot(args)
								}
							}
						}
					}
					if fc, ok := msg["function_call"].(map[string]any); ok {
						i.chatChoiceTool[choiceIdx] = true
						if args, ok := fc["arguments"].(string); ok {
							i.addJSONArgSnapshot(args)
						}
					}
				}
				if fr, ok := cm["finish_reason"].(string); ok && fr != "" {
					info.FinishDetected = true
					if fr == "length" || fr == "content_filter" {
						// Only flag tool truncation if THIS specific choice had a tool call.
						if i.chatChoiceTool[choiceIdx] {
							i.truncatedByCap = true
						}
					} else if i.openChatChoices[choiceIdx] {
						delete(i.openChatChoices, choiceIdx)
						closedToolInEvent = true
					}
					if !i.ResponseFailed && !i.HasIncompleteTools() {
						i.StreamCompleted = true
					}
				}
			}
		}

		// --- Gemini candidate text & finishReason detection ---
		if cands, ok := m["candidates"].([]any); ok {
			for _, cand := range cands {
				cm, ok := cand.(map[string]any)
				if !ok {
					continue
				}
				candHasTool := false
				if content, ok := cm["content"].(map[string]any); ok {
					if parts, ok := content["parts"].([]any); ok {
						for _, part := range parts {
							if pm, ok := part.(map[string]any); ok {
								if txt, ok := pm["text"].(string); ok && strings.TrimSpace(txt) != "" {
									i.HasTextOutput = true
								}
								if pm["functionCall"] != nil || pm["executableCode"] != nil {
									candHasTool = true
								}
							}
						}
					}
				}
				if fr, ok := cm["finishReason"].(string); ok && fr != "" {
					if fr == "STOP" {
						i.StreamCompleted = true
					} else if fr == "MAX_TOKENS" {
						if candHasTool {
							i.truncatedByCap = true
						}
						i.StreamCompleted = true
					} else if fr == "SAFETY" || fr == "RECITATION" || fr == "OTHER" || fr == "MALFORMED_FUNCTION_CALL" {
						i.ResponseFailed = true
						i.FailureReason = "gemini_finish:" + fr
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
	skipWalk := false
	if m, ok := obj.(map[string]any); ok {
		switch evType, _ := m["type"].(string); evType {
		case "response.function_call_arguments.delta", "response.custom_tool_call_input.delta":
			// Streaming argument fragments are already assembled into i.deltas/i.jsonArgStreams;
			// walking each 20-byte delta chunk into i.fragments would bloat variant counts on large tool calls.
			skipWalk = true
		case "content_block_delta":
			if d, ok := m["delta"].(map[string]any); ok {
				if dt, _ := d["type"].(string); dt == "input_json_delta" {
					skipWalk = true
				}
			}
		}
	}
	if !skipWalk {
		if err := i.walk(obj, 0, eventTool, "", &hitInWalk); err != nil {
			return EventInfo{}, err
		}
	}
	if hitInWalk || eventTool {
		i.Tool = true
		info.IsTool = true
	}

	if (closedToolInEvent || info.FinishDetected) && i.Tool && !info.ResponseFailed && !i.HasIncompleteTools() && !i.anthropicActive {
		info.CompletesTool = true
	}
	// Complete non-streaming Gemini functionCall frame inside SSE.
	if info.IsTool && !toolBefore && !i.HasIncompleteTools() && !i.anthropicActive {
		if m, ok := obj.(map[string]any); ok {
			if _, hasCand := m["candidates"]; hasCand {
				info.CompletesTool = true
			}
		}
	}
	info.ActiveTools = len(i.openTools) + len(i.openChatChoices)
	return info, nil
}

func isImageResult(item map[string]any) bool {
	result, _ := item["result"].(string)
	return item["type"] == "image_generation_call" && result != ""
}

func (i *Inspection) recordResponsesOutputSnapshots(container map[string]any) bool {
	output, _ := container["output"].([]any)
	hasImage := false
	for _, raw := range output {
		im, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		it, _ := im["type"].(string)
		hasImage = hasImage || isImageResult(im)
		if strings.EqualFold(it, "function_call") {
			if args, ok := im["arguments"].(string); ok {
				i.addJSONArgSnapshot(args)
			}
		}
		if isToolType(it) {
			if st, _ := im["status"].(string); st == "incomplete" || st == "failed" {
				i.truncatedByCap = true
			}
		}
	}
	return hasImage
}

// walk collects unique strings inside executable tool objects for security policy
// inspection while skipping non-executable media outputs like image_generation_call.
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
		if name, ok := v["type"].(string); ok {
			low := strings.ToLower(strings.ReplaceAll(name, "_", ""))
			if strings.Contains(low, "imagegeneration") || strings.Contains(low, "partialimage") {
				return nil
			}
			if isToolType(name) {
				inTool = true
				*hitTool = true
			}
		}
		localScope := combineScope(scope, extractScopeID(v, ""))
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
			// Skip protocol-level streaming delta arguments and already-tracked snapshots so
			// multi-hundred-chunk streaming tool calls do not explode fragment/variant counts.
			if inspectChild {
				if s, isStr := child.(string); isStr {
					if key == "arguments" {
						if _, tracked := i.seenSnapshot[strings.TrimSpace(s)]; tracked {
							continue
						}
						if len(i.openChatChoices) > 0 {
							continue
						}
					}
					if key == "partial_json" {
						continue
					}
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
		i.addFragment(v)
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
