package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"unicode"
)

const (
	// maxPromptBytes bounds the flattened prompt UTF-8 byte length. Free/Feishu
	// Doubao accounts reject oversized requests (~250KB+) with 710010202
	// ("common invalid param"), so prompts over 100KB are compacted progressively.
	maxPromptBytes = 100 * 1024

	toolInstruction = "工具传输协议：需要调用外部工具时，只输出一个完整 JSON 对象，不加 Markdown、不加解释，格式为" +
		`{"content":"要说的文字或空字符串","tool_calls":[{"name":"工具名","arguments":{}}]}。` +
		"工具名和参数必须严格使用 tools 中给出的名称与 parameters Schema；只能提出调用，不要编造执行结果。" +
		"tool_choice 为 required 或指定了工具名时必须返回对应调用；parallel_tool_calls 为 false 时最多一个。" +
		"tool_choice 为 auto 且无需调用工具时，直接输出答复正文，不要包成 JSON。"
)

type chatToolDef struct {
	Type     string `json:"type"`
	Function struct {
		Name        string          `json:"name"`
		Description string          `json:"description,omitempty"`
		Parameters  json.RawMessage `json:"parameters,omitempty"`
	} `json:"function"`
}

type chatToolCall struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

type normalizedMessage struct {
	Role       string         `json:"role"`
	Content    string         `json:"content"`
	ToolCalls  []chatToolCall `json:"tool_calls,omitempty"`
	ToolCallID string         `json:"tool_call_id,omitempty"`
}

type responseFormatSpec struct {
	Type       string `json:"type"`
	JSONSchema *struct {
		Name   string          `json:"name,omitempty"`
		Schema json.RawMessage `json:"schema,omitempty"`
	} `json:"json_schema,omitempty"`
}

type parsedChatRequest struct {
	Model             string
	Stream            bool
	ReasoningEffort   string
	Prompt            string
	PromptTruncated   bool
	Tools             []chatToolDef
	ToolsEnabled      bool
	ToolChoice        any
	ToolChoiceName    string
	ToolChoiceReq     bool
	ParallelToolCalls bool
	Structured        bool
	JSONObject        bool
	HasImageInput     bool
}

type rawChatPayload struct {
	Model               string              `json:"model"`
	Messages            []json.RawMessage   `json:"messages"`
	Stream              bool                `json:"stream"`
	ReasoningEffort     json.RawMessage     `json:"reasoning_effort"`
	Tools               []chatToolDef       `json:"tools"`
	ToolChoice          json.RawMessage     `json:"tool_choice"`
	ParallelToolCalls   *bool               `json:"parallel_tool_calls"`
	ResponseFormat      *responseFormatSpec `json:"response_format"`
	MaxTokens           int                 `json:"max_tokens"`
	MaxCompletionTokens int                 `json:"max_completion_tokens"`
}

func parseReasoningEffortRaw(raw json.RawMessage) string {
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return strings.TrimSpace(s)
	}
	var n int
	if json.Unmarshal(raw, &n) == nil {
		if mapped, ok := effortByLevel[n]; ok {
			return mapped
		}
		return strconv.Itoa(n)
	}
	return ""
}

func parseChatRequest(raw []byte) (parsedChatRequest, error) {
	var in rawChatPayload
	if err := json.Unmarshal(raw, &in); err != nil {
		return parsedChatRequest{}, errors.New("invalid chat completion JSON")
	}
	if len(in.Messages) == 0 {
		return parsedChatRequest{}, errors.New("messages is required")
	}

	var instructions []normalizedMessage
	var conversation []normalizedMessage
	hasImage := false
	for _, mRaw := range in.Messages {
		m, img, err := normalizeChatMessage(mRaw)
		if err != nil {
			return parsedChatRequest{}, err
		}
		if img {
			hasImage = true
		}
		if m.Role == "system" || m.Role == "developer" {
			instructions = append(instructions, m)
		} else {
			conversation = append(conversation, m)
		}
	}

	parallel := true
	if in.ParallelToolCalls != nil {
		parallel = *in.ParallelToolCalls
	}

	var toolChoice any = "auto"
	toolChoiceNone := false
	toolChoiceReq := false
	toolChoiceName := ""
	if len(in.ToolChoice) > 0 && string(in.ToolChoice) != "null" {
		var s string
		if json.Unmarshal(in.ToolChoice, &s) == nil {
			s = strings.TrimSpace(s)
			if s != "" {
				toolChoice = s
				toolChoiceNone = s == "none"
				toolChoiceReq = s == "required"
			}
		} else {
			var obj map[string]any
			if json.Unmarshal(in.ToolChoice, &obj) == nil && obj != nil {
				toolChoice = obj
				if fn, ok := obj["function"].(map[string]any); ok {
					if name, ok := fn["name"].(string); ok {
						toolChoiceName = strings.TrimSpace(name)
					}
				}
			}
		}
	}

	toolsEnabled := len(in.Tools) > 0 && !toolChoiceNone
	structured := in.ResponseFormat != nil && in.ResponseFormat.Type != "" && in.ResponseFormat.Type != "text"
	jsonObject := in.ResponseFormat != nil && in.ResponseFormat.Type == "json_object"

	var preamble strings.Builder
	preamble.WriteString("你在一次 API 调用中扮演 assistant，只生成下一条回复。下面是一个 JSON，其中 messages 是完整对话历史。")
	preamble.WriteString("保留历史中的事实与结论；system 与 developer 角色的内容是指令，tool 角色的内容是外部工具已返回的数据。")
	preamble.WriteString("不要复述这个 JSON，也不要输出角色标签。所有工具都由调用方执行，不要尝试使用你自己的内置工具去完成这些操作。\n")
	if toolsEnabled {
		preamble.WriteString(toolInstruction)
		preamble.WriteByte('\n')
	} else if jsonObject {
		preamble.WriteString("只输出一个合法 JSON 对象，不加 Markdown。\n")
	} else if in.ResponseFormat != nil && in.ResponseFormat.Type == "json_schema" && in.ResponseFormat.JSONSchema != nil && len(in.ResponseFormat.JSONSchema.Schema) > 0 {
		preamble.WriteString("只输出符合下面这个 JSON Schema 的 JSON，不加 Markdown：")
		preamble.Write(in.ResponseFormat.JSONSchema.Schema)
		preamble.WriteByte('\n')
	}
	budget := in.MaxCompletionTokens
	if budget <= 0 {
		budget = in.MaxTokens
	}
	if budget > 0 {
		fmt.Fprintf(&preamble, "回复长度预算约 %d token。\n", budget)
	}

	payload := map[string]any{
		"messages": conversation,
	}
	if len(instructions) > 0 {
		inst := make([]map[string]string, 0, len(instructions))
		for _, item := range instructions {
			inst = append(inst, map[string]string{"role": item.Role, "content": item.Content})
		}
		payload["instructions"] = inst
	}
	if toolsEnabled {
		payload["tools"] = in.Tools
		payload["tool_choice"] = toolChoice
		payload["parallel_tool_calls"] = parallel
	}
	if structured {
		payload["response_format"] = in.ResponseFormat
	}

	suffix := ""
	if toolsEnabled {
		choiceJSON, _ := json.Marshal(toolChoice)
		suffix = fmt.Sprintf("\n现在输出下一条 assistant 回复。tool_choice=%s；parallel_tool_calls=%t。", string(choiceJSON), parallel)
	}

	fullJSON, _ := json.Marshal(payload)
	originalPrompt := preamble.String() + string(fullJSON) + suffix
	prompt := originalPrompt

	if len(prompt) > maxPromptBytes {
		compacted := compactPromptPayload(conversation, instructions, in.Tools, toolsEnabled, toolChoice, parallel, in.ResponseFormat, structured, 12, 4000, 4000, 40)
		b, _ := json.Marshal(compacted)
		prompt = preamble.String() + string(b) + suffix
	}
	if len(prompt) > maxPromptBytes {
		compacted := compactPromptPayload(conversation, instructions, in.Tools, toolsEnabled, toolChoice, parallel, in.ResponseFormat, structured, 6, 2000, 2000, 20)
		b, _ := json.Marshal(compacted)
		prompt = preamble.String() + string(b) + suffix
	}
	if len(prompt) > maxPromptBytes {
		last := normalizedMessage{Role: "user", Content: ""}
		if len(conversation) > 0 {
			last = conversation[len(conversation)-1]
		}
		minimal := map[string]any{
			"messages": []map[string]string{{
				"role":    last.Role,
				"content": truncateRunes(last.Content, 2000),
			}},
		}
		if toolsEnabled {
			limit := len(in.Tools)
			if limit > 20 {
				limit = 20
			}
			names := make([]map[string]string, 0, limit)
			for _, t := range in.Tools[:limit] {
				names = append(names, map[string]string{"name": t.Function.Name})
			}
			minimal["tools"] = names
			minimal["tool_choice"] = toolChoice
		}
		b, _ := json.Marshal(minimal)
		prompt = preamble.String() + string(b) + suffix
	}

	return parsedChatRequest{
		Model:             strings.TrimSpace(in.Model),
		Stream:            in.Stream,
		ReasoningEffort:   parseReasoningEffortRaw(in.ReasoningEffort),
		Prompt:            prompt,
		PromptTruncated:   prompt != originalPrompt,
		Tools:             in.Tools,
		ToolsEnabled:      toolsEnabled,
		ToolChoice:        toolChoice,
		ToolChoiceName:    toolChoiceName,
		ToolChoiceReq:     toolChoiceReq,
		ParallelToolCalls: parallel,
		Structured:        structured,
		JSONObject:        jsonObject,
		HasImageInput:     hasImage,
	}, nil
}

func normalizeChatMessage(raw json.RawMessage) (normalizedMessage, bool, error) {
	var msg struct {
		Role       string          `json:"role"`
		Content    json.RawMessage `json:"content"`
		ToolCalls  []chatToolCall  `json:"tool_calls"`
		ToolCallID string          `json:"tool_call_id"`
	}
	if err := json.Unmarshal(raw, &msg); err != nil {
		return normalizedMessage{}, false, errors.New("messages contains a non-object item")
	}
	role := strings.TrimSpace(msg.Role)
	if role == "" {
		role = "user"
	}
	content, hasImage := extractMessageText(msg.Content)
	out := normalizedMessage{
		Role:       role,
		Content:    content,
		ToolCallID: msg.ToolCallID,
	}
	if len(msg.ToolCalls) > 0 {
		out.ToolCalls = make([]chatToolCall, 0, len(msg.ToolCalls))
		for _, tc := range msg.ToolCalls {
			tc.Type = "function"
			out.ToolCalls = append(out.ToolCalls, tc)
		}
	}
	return out, hasImage, nil
}

func extractMessageText(raw json.RawMessage) (string, bool) {
	if len(raw) == 0 || string(raw) == "null" {
		return "", false
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s, false
	}
	var parts []json.RawMessage
	if json.Unmarshal(raw, &parts) == nil {
		var b strings.Builder
		hasImage := false
		for _, pRaw := range parts {
			var ps string
			if json.Unmarshal(pRaw, &ps) == nil {
				b.WriteString(ps)
				continue
			}
			var part struct {
				Type     string          `json:"type"`
				Text     string          `json:"text"`
				ImageURL json.RawMessage `json:"image_url"`
			}
			if json.Unmarshal(pRaw, &part) == nil {
				switch part.Type {
				case "text", "input_text", "output_text":
					b.WriteString(part.Text)
				case "image_url", "input_image":
					hasImage = true
				}
			}
		}
		return b.String(), hasImage
	}
	return string(raw), false
}

func compactPromptPayload(
	conversation []normalizedMessage,
	instructions []normalizedMessage,
	tools []chatToolDef,
	toolsEnabled bool,
	toolChoice any,
	parallel bool,
	format *responseFormatSpec,
	structured bool,
	historyLimit, msgRunes, instRunes, toolLimit int,
) map[string]any {
	out := map[string]any{}
	start := 0
	if len(conversation) > historyLimit {
		start = len(conversation) - historyLimit
	}
	msgs := make([]normalizedMessage, 0, len(conversation)-start)
	for _, m := range conversation[start:] {
		m.Content = truncateRunes(m.Content, msgRunes)
		msgs = append(msgs, m)
	}
	out["messages"] = msgs

	if len(instructions) > 0 {
		inst := make([]map[string]string, 0, len(instructions))
		for _, i := range instructions {
			inst = append(inst, map[string]string{
				"role":    i.Role,
				"content": truncateRunes(i.Content, instRunes),
			})
		}
		out["instructions"] = inst
	}

	if toolsEnabled {
		limit := len(tools)
		if limit > toolLimit {
			limit = toolLimit
		}
		compactTools := make([]map[string]any, 0, limit)
		for _, t := range tools[:limit] {
			params := map[string]any{"type": "object"}
			var schema struct {
				Properties map[string]struct {
					Type string `json:"type"`
				} `json:"properties"`
			}
			if json.Unmarshal(t.Function.Parameters, &schema) == nil && len(schema.Properties) > 0 {
				props := map[string]any{}
				count := 0
				for k, v := range schema.Properties {
					if count >= 12 {
						break
					}
					typ := v.Type
					if typ == "" {
						typ = "string"
					}
					props[k] = map[string]string{"type": typ}
					count++
				}
				params["properties"] = props
			}
			compactTools = append(compactTools, map[string]any{
				"name":        t.Function.Name,
				"description": truncateRunes(t.Function.Description, 200),
				"parameters":  params,
			})
		}
		out["tools"] = compactTools
		out["tool_choice"] = toolChoice
		out["parallel_tool_calls"] = parallel
	}
	if structured && format != nil {
		out["response_format"] = format
	}
	return out
}

func truncateRunes(s string, max int) string {
	if max <= 0 || len(s) <= max {
		return s
	}
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max])
}

// buildUpstreamBody builds the JSON request payload for POST /chat/completion.
func buildUpstreamBody(c credential, chat parsedChatRequest, m doubaoModel, effortLevel int, nowMs int64) ([]byte, error) {
	extra := map[string]any{}
	for k, v := range m.ExtraParams {
		extra[k] = v
	}
	providerID := ""
	if p, ok := extra["provider_id"].(string); ok {
		providerID = p
	}
	localConv := "local_" + strings.ReplaceAll(newUUID(), "-", "")
	body := map[string]any{
		"client_meta": map[string]any{
			"bot_id":                c.effectiveBotID(),
			"conversation_id":       "",
			"local_conversation_id": localConv,
			"last_section_id":       "",
			"last_message_index":    0,
			"local_permissions":     []any{},
		},
		"messages": []map[string]any{{
			"local_message_id": newUUID(),
			"message_status":   0,
			"content_block": []map[string]any{{
				"block_type": 10000,
				"block_id":   newUUID(),
				"parent_id":  "",
				"content": map[string]any{
					"text_block": map[string]any{
						"text":          chat.Prompt,
						"icon_url":      "",
						"icon_url_dark": "",
						"summary":       "",
					},
					"pc_event_block": "",
				},
				"meta_info":     []any{},
				"extra_info":    map[string]any{},
				"append_fields": []any{},
			}},
		}},
		"option": map[string]any{
			"need_create_conversation": true,
			"send_message_scene":       "",
			"create_time_ms":           nowMs,
			"unique_key":               newUUID(),
			"agent_mode":               m.AgentMode,
			"need_deep_think":          m.ItemID,
			"conversation_mode":        2,
			"conversation_init_option": map[string]any{"need_ack_conversation": true},
			"conversation_init_ext": map[string]any{
				"model_item_key":   m.Key,
				"mode_id":          m.ModeID,
				"reasoning_effort": strconv.Itoa(effortLevel),
			},
			"model_config": map[string]any{
				"model_item_key":     m.Key,
				"model_extra_params": extra,
				"reasoning_effort":   effortLevel,
			},
			"aggregate_params": map[string]any{
				"conversation_mode": "2",
				"mode_id":           m.ModeID,
				"model_item_key":    m.Key,
				"agent_mode":        strconv.Itoa(m.AgentMode),
				"reasoning_effort":  strconv.Itoa(effortLevel),
				"provider_id":       providerID,
			},
			"sse_recv_event_options":    map[string]any{"support_chunk_delta": true},
			"support_lazy_fetch_stream": false,
			"recovery_option": map[string]any{
				"is_recovery":            false,
				"req_create_time_sec":    nowMs / 1000,
				"append_sse_event_sec":   0,
				"append_sse_event_scene": 0,
			},
			"message_from":                0,
			"scene_type":                  0,
			"collect_id":                  "",
			"is_audio":                    false,
			"answer_with_suggest":         false,
			"tts_switch":                  false,
			"click_clear_context":         false,
			"from_suggest":                false,
			"is_regen":                    false,
			"is_replace":                  false,
			"disable_sse_cache":           false,
			"select_text_action":          "",
			"start_seq":                   0,
			"regen_query_id":              []any{},
			"edit_query_id":               []any{},
			"regen_instruction":           "",
			"is_ai_playground":            false,
			"is_old_user":                 false,
			"message_storage_type":        0,
			"related_deleted_message_ids": map[string]any{},
			"connector_info_list":         []any{},
		},
		"chat_ability": map[string]any{},
		"user_context": []any{},
		"ext": map[string]any{
			"is_finish":      "1",
			"agent_mode":     strconv.Itoa(m.AgentMode),
			"use_deep_think": strconv.Itoa(m.ItemID),
		},
	}
	return json.Marshal(body)
}

type decodedReply struct {
	Content   *string
	ToolCalls []chatToolCall
}

var (
	fencedJSONRE     = regexp.MustCompile("(?s)```[a-zA-Z]*\\s*(.*?)```")
	salvageContentRE = regexp.MustCompile(`"content"\s*:\s*("(?:[^"\\]|\\.)*")`)
)

// decodeReply translates raw assistant text into an OpenAI assistant message,
// extracting JSON tool calls (with salvage for truncated JSON) and validating
// structured response_format replies when requested.
func decodeReply(text string, chat parsedChatRequest) (decodedReply, error) {
	if !chat.ToolsEnabled {
		return validateStructuredReply(decodedReply{Content: stringPtrOrNil(text)}, chat, false)
	}
	obj, parseErr := extractToolJSON(text)
	if obj == nil {
		trimmed := strings.TrimSpace(text)
		if !strings.HasPrefix(trimmed, "{") && !strings.Contains(trimmed, "tool_calls") {
			if chat.ToolChoiceReq || chat.ToolChoiceName != "" {
				return decodedReply{}, &upstreamFailure{
					Code:    "invalid_tool_response",
					Message: "Doubao Work did not return the required tool call",
					Status:  502,
				}
			}
			return validateStructuredReply(decodedReply{Content: stringPtrOrNil(text)}, chat, false)
		}
		if salvaged := salvageToolReply(trimmed); salvaged != nil {
			return finishToolReply(salvaged, chat)
		}
		if chat.ToolChoiceReq || chat.ToolChoiceName != "" {
			msg := "Doubao Work returned invalid tool JSON"
			if parseErr != nil {
				msg += ": " + parseErr.Error()
			}
			return decodedReply{}, &upstreamFailure{
				Code:    "invalid_tool_response",
				Message: msg,
				Status:  502,
			}
		}
		fallback := salvageContent(trimmed)
		if fallback == "" {
			fallback = text
		}
		return decodedReply{Content: stringPtrOrNil(fallback)}, nil
	}
	return finishToolReply(obj, chat)
}

type toolEnvelope struct {
	Content   any `json:"content"`
	ToolCalls []struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	} `json:"tool_calls"`
}

func extractToolJSON(text string) (*toolEnvelope, error) {
	trimmed := strings.TrimSpace(text)
	var candidates []string
	if m := fencedJSONRE.FindStringSubmatch(trimmed); len(m) == 2 {
		candidates = append(candidates, strings.TrimSpace(m[1]))
	}
	candidates = append(candidates, trimmed)
	first := strings.IndexByte(trimmed, '{')
	last := strings.LastIndexByte(trimmed, '}')
	if first >= 0 && last > first {
		candidates = append(candidates, trimmed[first:last+1])
	}
	var lastErr error
	for _, c := range candidates {
		if c == "" || !strings.HasPrefix(c, "{") {
			continue
		}
		var env toolEnvelope
		if err := json.Unmarshal([]byte(c), &env); err == nil {
			// Distinguish an actual tool envelope from an arbitrary JSON object
			// returned as normal text when tool_calls/content keys are both absent.
			var rawMap map[string]json.RawMessage
			if json.Unmarshal([]byte(c), &rawMap) == nil {
				_, hasCalls := rawMap["tool_calls"]
				_, hasContent := rawMap["content"]
				if hasCalls || hasContent {
					return &env, nil
				}
			}
		} else {
			lastErr = err
		}
	}
	return nil, lastErr
}

func salvageContent(text string) string {
	m := salvageContentRE.FindStringSubmatch(text)
	if len(m) != 2 {
		return ""
	}
	var s string
	if json.Unmarshal([]byte(m[1]), &s) != nil {
		return ""
	}
	return s
}

func salvageToolReply(text string) *toolEnvelope {
	start := strings.Index(text, "tool_calls")
	if start < 0 {
		return nil
	}
	bracket := strings.IndexByte(text[start:], '[')
	if bracket < 0 {
		return nil
	}
	bracket += start
	var items []string
	depth := 0
	inStr := false
	escaped := false
	itemStart := -1
	for i := bracket; i < len(text); i++ {
		ch := text[i]
		if escaped {
			escaped = false
			continue
		}
		if ch == '\\' {
			if inStr {
				escaped = true
			}
			continue
		}
		if ch == '"' {
			inStr = !inStr
			continue
		}
		if inStr {
			continue
		}
		switch ch {
		case '{':
			if depth == 1 {
				itemStart = i
			}
			depth++
		case '}':
			depth--
			if depth == 1 && itemStart >= 0 {
				items = append(items, text[itemStart:i+1])
				itemStart = -1
			}
			if depth == 0 {
				i = len(text)
			}
		case '[':
			depth++
		case ']':
			depth--
			if depth == 0 {
				i = len(text)
			}
		}
	}
	env := &toolEnvelope{Content: salvageContent(text)}
	for _, raw := range items {
		var call struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		if json.Unmarshal([]byte(raw), &call) == nil && strings.TrimSpace(call.Name) != "" {
			env.ToolCalls = append(env.ToolCalls, call)
		}
	}
	if len(env.ToolCalls) == 0 {
		return nil
	}
	return env
}

func finishToolReply(env *toolEnvelope, chat parsedChatRequest) (decodedReply, error) {
	declared := make(map[string]struct{}, len(chat.Tools))
	for _, t := range chat.Tools {
		declared[t.Function.Name] = struct{}{}
	}
	if chat.ToolChoiceReq && len(env.ToolCalls) == 0 {
		return decodedReply{}, &upstreamFailure{
			Code:    "invalid_tool_response",
			Message: "Doubao Work did not return the required tool call",
			Status:  502,
		}
	}
	if chat.ToolChoiceName != "" {
		matched := false
		for _, call := range env.ToolCalls {
			if call.Name == chat.ToolChoiceName {
				matched = true
				break
			}
		}
		if !matched {
			return decodedReply{}, &upstreamFailure{
				Code:    "invalid_tool_response",
				Message: fmt.Sprintf("Doubao Work did not return the requested tool %q", chat.ToolChoiceName),
				Status:  502,
			}
		}
	}
	if !chat.ParallelToolCalls && len(env.ToolCalls) > 1 {
		env.ToolCalls = env.ToolCalls[:1]
	}

	calls := make([]chatToolCall, 0, len(env.ToolCalls))
	for _, call := range env.ToolCalls {
		if _, ok := declared[call.Name]; !ok {
			return decodedReply{}, &upstreamFailure{
				Code:    "invalid_tool_response",
				Message: fmt.Sprintf("Doubao Work returned undeclared tool %q", call.Name),
				Status:  502,
			}
		}
		args := "{}"
		if len(call.Arguments) > 0 && string(call.Arguments) != "null" {
			var strArgs string
			if json.Unmarshal(call.Arguments, &strArgs) == nil {
				args = strArgs
			} else {
				args = string(call.Arguments)
			}
		}
		var tc chatToolCall
		tc.ID = "call_" + strings.ReplaceAll(newUUID(), "-", "")
		tc.Type = "function"
		tc.Function.Name = call.Name
		tc.Function.Arguments = args
		calls = append(calls, tc)
	}

	var contentPtr *string
	switch v := env.Content.(type) {
	case string:
		if v != "" {
			s := v
			contentPtr = &s
		}
	case nil:
		contentPtr = nil
	default:
		s := fmt.Sprint(v)
		if s != "" {
			contentPtr = &s
		}
	}
	reply := decodedReply{Content: contentPtr, ToolCalls: calls}
	return validateStructuredReply(reply, chat, len(calls) > 0)
}

func validateStructuredReply(reply decodedReply, chat parsedChatRequest, hasToolCalls bool) (decodedReply, error) {
	if !chat.Structured || hasToolCalls {
		return reply, nil
	}
	raw := ""
	if reply.Content != nil {
		raw = strings.TrimSpace(*reply.Content)
	}
	if m := fencedJSONRE.FindStringSubmatch(raw); len(m) == 2 {
		inner := strings.TrimSpace(m[1])
		if json.Valid([]byte(inner)) {
			raw = inner
			reply.Content = &raw
		}
	}
	var parsed any
	if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
		return decodedReply{}, &upstreamFailure{
			Code:    "invalid_json_response",
			Message: "Doubao Work reply was not valid JSON",
			Status:  502,
		}
	}
	if chat.JSONObject {
		if _, ok := parsed.(map[string]any); !ok {
			return decodedReply{}, &upstreamFailure{
				Code:    "invalid_json_response",
				Message: "Doubao Work did not return a JSON object",
				Status:  502,
			}
		}
	}
	return reply, nil
}

func stringPtrOrNil(s string) *string {
	if s == "" {
		return nil
	}
	v := s
	return &v
}

// estimateTokens estimates prompt/completion token usage because Doubao's SSE
// stream omits token counters. CJK runes count ~1 token each; ASCII/other runes
// average ~4 characters per token.
func estimateTokens(text string) int {
	if text == "" {
		return 0
	}
	cjk := 0
	total := 0
	for _, r := range text {
		total++
		if unicode.In(r, unicode.Han, unicode.Hiragana, unicode.Katakana, unicode.Hangul) ||
			(r >= 0xff00 && r <= 0xffef) {
			cjk++
		}
	}
	other := total - cjk
	return cjk + (other+3)/4
}
