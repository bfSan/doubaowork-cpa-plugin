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
	Messages            []normalizedMessage
	Current             int // first new query; parallel tool results form a single batch
	SessionID           string
	NoStore             bool
	StoreTrue           bool
	MaxTokens           int
	MaxCompletionTokens int
	Tools               json.RawMessage
	ToolDefs            []chatToolDef
	Choice              json.RawMessage
	Parallel            *bool
	Functions           map[string][]string
	Required            bool
	Named               string
	Model               string
	Stream              bool
	ReasoningEffort     string
	Structured          bool
	JSONObject          bool
	JSONSchema          json.RawMessage
	HasImageInput       bool
}

type rawChatPayload struct {
	SessionID           string              `json:"session_id"`
	SessionAlias        string              `json:"sessionId"`
	Store               storageConsent      `json:"store"`
	Model               string              `json:"model"`
	Messages            []json.RawMessage   `json:"messages"`
	Stream              bool                `json:"stream"`
	ReasoningEffort     json.RawMessage     `json:"reasoning_effort"`
	Tools               json.RawMessage     `json:"tools"`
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

	native := getConfig().NativeTools
	var conversation []normalizedMessage
	hasImage := false
	for i, mRaw := range in.Messages {
		m, img, err := normalizeChatMessage(mRaw)
		if err != nil {
			return parsedChatRequest{}, err
		}
		if img {
			if i != len(in.Messages)-1 || m.Role != "user" {
				if !native {
					return parsedChatRequest{}, errors.New("images are only supported on the current user message")
				}
				if strings.TrimSpace(m.Content) == "" {
					m.Content = "[image]"
				} else {
					m.Content += "\n[image]"
				}
			} else {
				hasImage = true
			}
		}
		conversation = append(conversation, m)
	}

	var toolChoice any = "auto"
	toolChoiceReq := false
	toolChoiceName := ""
	if len(in.ToolChoice) > 0 && string(in.ToolChoice) != "null" {
		if err := json.Unmarshal(in.ToolChoice, &toolChoice); err != nil {
			return parsedChatRequest{}, errors.New("invalid tool_choice")
		}
		switch choice := toolChoice.(type) {
		case string:
			toolChoiceReq = choice == "required"
		case map[string]any:
			if choice["type"] != "function" {
				return parsedChatRequest{}, errors.New("unsupported tool_choice type")
			}
			fn, _ := choice["function"].(map[string]any)
			toolChoiceName, _ = fn["name"].(string)
		default:
			return parsedChatRequest{}, errors.New("invalid tool_choice")
		}
	}
	current := len(conversation) - 1
	switch conversation[current].Role {
	case "user":
	case "tool":
		for current > 0 && conversation[current-1].Role == "tool" {
			current--
		}
	default:
		return parsedChatRequest{}, errors.New("expected a new user message or paired tool results")
	}
	if in.MaxTokens < 0 || in.MaxCompletionTokens < 0 {
		return parsedChatRequest{}, errors.New("invalid output token limit")
	}
	if in.ResponseFormat != nil && in.ResponseFormat.Type != "" && in.ResponseFormat.Type != "text" && in.ResponseFormat.Type != "json_object" {
		if !native || in.ResponseFormat.Type != "json_schema" {
			return parsedChatRequest{}, errors.New("unsupported response_format; schema enforcement is unavailable")
		}
	}
	if in.SessionID == "" {
		in.SessionID = in.SessionAlias
	} else if in.SessionAlias != "" && in.SessionID != in.SessionAlias {
		return parsedChatRequest{}, errors.New("conflicting session identifiers")
	}
	var tools []chatToolDef
	if len(in.Tools) > 0 && json.Unmarshal(in.Tools, &tools) != nil {
		return parsedChatRequest{}, errors.New("invalid tools")
	}
	if err := validateTurns(conversation, tools, toolChoice, toolChoiceName, toolChoiceReq); err != nil {
		return parsedChatRequest{}, err
	}
	var jsonSchema json.RawMessage
	if in.ResponseFormat != nil && in.ResponseFormat.Type == "json_schema" && in.ResponseFormat.JSONSchema != nil {
		jsonSchema = in.ResponseFormat.JSONSchema.Schema
	}
	chat := parsedChatRequest{
		Messages: conversation, Current: current, SessionID: in.SessionID, NoStore: in.Store == "false", StoreTrue: in.Store == "true",
		MaxTokens: in.MaxTokens, MaxCompletionTokens: in.MaxCompletionTokens,
		Tools: in.Tools, ToolDefs: tools, Choice: in.ToolChoice, Parallel: in.ParallelToolCalls,
		Required: toolChoiceReq || toolChoiceName != "", Named: toolChoiceName,
		Model:           strings.TrimSpace(in.Model),
		Stream:          in.Stream,
		ReasoningEffort: parseReasoningEffortRaw(in.ReasoningEffort),
		Structured:      in.ResponseFormat != nil && (in.ResponseFormat.Type == "json_object" || in.ResponseFormat.Type == "json_schema"),
		JSONObject:      in.ResponseFormat != nil && in.ResponseFormat.Type == "json_object",
		JSONSchema:      jsonSchema,
		HasImageInput:   hasImage,
	}
	if len(tools) == 0 || toolChoice == "none" {
		// Do not disclose a disabled catalog even if the upstream ignores tool_choice.
		chat.Tools = nil
		chat.ToolDefs = nil
		chat.Choice = nil
		chat.Parallel = nil
	} else {
		chat.Functions = make(map[string][]string, len(tools))
		for _, tool := range tools {
			var schema struct {
				Type     string   `json:"type"`
				Required []string `json:"required"`
			}
			f := tool.Function
			trimmedParams := strings.TrimSpace(string(f.Parameters))
			if trimmedParams != "" && trimmedParams != "null" {
				if !objectJSON(trimmedParams) || json.Unmarshal(f.Parameters, &schema) != nil || (schema.Type != "" && schema.Type != "object") {
					return parsedChatRequest{}, errors.New("invalid function parameters")
				}
			}
			chat.Functions[f.Name] = schema.Required
		}
	}
	if size, limit := chat.inputBytes(), getConfig().MaxPromptKiB*1024; size > limit {
		return parsedChatRequest{}, fmt.Errorf("context_length_exceeded: serialized input %d bytes exceeds plugin limit %d bytes (max_prompt_kib); reduce tools or compact history", size, limit)
	}
	return chat, nil
}

func (chat parsedChatRequest) inputBytes() int {
	data, _ := json.Marshal(chat.Messages)
	return len(data) + len(chat.Tools) + len(chat.Choice)
}

func normalizeChatMessage(raw json.RawMessage) (normalizedMessage, bool, error) {
	var msg struct {
		Role         string          `json:"role"`
		Content      json.RawMessage `json:"content"`
		ToolCalls    []chatToolCall  `json:"tool_calls"`
		ToolCallID   string          `json:"tool_call_id"`
		FunctionCall json.RawMessage `json:"function_call"`
	}
	if err := json.Unmarshal(raw, &msg); err != nil {
		return normalizedMessage{}, false, errors.New("messages contains a non-object item")
	}
	role := strings.TrimSpace(msg.Role)
	switch role {
	case "user", "assistant", "tool", "system", "developer":
	default:
		return normalizedMessage{}, false, errors.New("missing or unsupported role")
	}
	if msg.FunctionCall != nil || role != "assistant" && len(msg.ToolCalls) > 0 || role != "tool" && msg.ToolCallID != "" {
		return normalizedMessage{}, false, errors.New("tool role mismatch")
	}
	for _, tc := range msg.ToolCalls {
		if tc.Type != "" && tc.Type != "function" {
			return normalizedMessage{}, false, errors.New("unsupported historical tool type")
		}
	}
	text, img, err := extractMessageText(msg.Content)
	if err != nil {
		return normalizedMessage{}, false, err
	}
	if text == "" && !img && len(msg.ToolCalls) == 0 && role != "tool" {
		return normalizedMessage{}, false, errors.New("empty message")
	}
	return normalizedMessage{Role: role, Content: text, ToolCallID: msg.ToolCallID, ToolCalls: msg.ToolCalls}, img, nil
}
func extractMessageText(raw json.RawMessage) (string, bool, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return "", false, nil
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s, false, nil
	}
	var parts []struct {
		Type string  `json:"type"`
		Text *string `json:"text"`
	}
	invalid := errors.New("unsupported message content; refusing to drop history")
	if json.Unmarshal(raw, &parts) != nil {
		return "", false, invalid
	}
	var b strings.Builder
	image := false
	for _, part := range parts {
		switch part.Type {
		case "text", "input_text", "output_text":
			if part.Text == nil {
				return "", false, invalid
			}
			b.WriteString(*part.Text)
		case "image_url", "input_image", "image":
			image = true
		default:
			return "", false, invalid
		}
	}
	return b.String(), image, nil
}

// Work text is always a literal block, never an instruction to interpret JSON.
func textBlocks(text string) []map[string]any {
	return []map[string]any{{
		"block_type": 10000, "block_id": newUUID(), "parent_id": "",
		"content":   map[string]any{"text_block": map[string]string{"text": text, "icon_url": "", "icon_url_dark": "", "summary": ""}, "pc_event_block": ""},
		"meta_info": []any{}, "extra_info": map[string]any{}, "append_fields": []any{},
	}}
}

func buildUpstreamBody(c credential, chat parsedChatRequest, m doubaoModel, effortLevel int, nowMs int64, turn *workTurn) ([]byte, error) {
	if turn == nil || turn.slot == nil || len(turn.queries) != 1 || (turn.local == "") == (turn.prior.id == "") ||
		chat.Current < 0 || chat.Current != len(chat.Messages)-1 || chat.Messages[chat.Current].Role != "user" ||
		len(chat.Tools) > 0 || chat.HasImageInput || chat.Structured || chat.NoStore {
		return nil, errors.New("expected a bound Work text turn")
	}
	extra := map[string]any{}
	for k, v := range m.ExtraParams {
		extra[k] = v
	}
	providerID := ""
	if p, ok := extra["provider_id"].(string); ok {
		providerID = p
	}
	// Office shares the chat endpoint. New cloud tasks declare the runtime both
	// on the message and in conversation metadata; never attach a local device.
	const cloudVM = 1
	agentTask := map[string]int{"runtime_type": cloudVM}
	task := map[string]any{"runtime_type": cloudVM, "agent_task_param": agentTask}
	agentJSON, _ := json.Marshal(agentTask)
	taskJSON, _ := json.Marshal(task)
	meta := map[string]any{"bot_id": c.effectiveBotID(), "conversation_id": turn.prior.id, "last_section_id": turn.prior.section, "last_message_index": turn.prior.index, "local_permissions": []any{}}
	ext := map[string]string{"agent_mode": strconv.Itoa(defaultAgentMd), "is_finish": "1", "use_deep_think": strconv.Itoa(m.ItemID), "general_task_param": string(taskJSON)}
	messages := []map[string]any{{"local_message_id": turn.queries[0], "message_status": 0, "content_block": textBlocks(chat.Messages[chat.Current].Content)}}
	option := map[string]any{
		"need_create_conversation": turn.local != "",
		"send_message_scene":       "",
		"create_time_ms":           nowMs,
		"unique_key":               newUUID(),
		"agent_mode":               defaultAgentMd,
		"need_deep_think":          m.ItemID,
		"general_task_param":       task,
		"model_config": map[string]any{
			"model_item_key":     m.Key,
			"model_extra_params": extra,
			"reasoning_effort":   effortLevel,
		},
		"aggregate_params": map[string]any{
			"mention_skill_list": "[]", "mention_plugin_list": "[]", "mention_ext": "[{}]",
			"conversation_mode": "",
			"mode_id":           m.ModeID,
			"model_item_key":    m.Key,
			"agent_mode":        strconv.Itoa(defaultAgentMd),
			"reasoning_effort":  strconv.Itoa(effortLevel),
			"provider_id":       providerID,
		},
		"sse_recv_event_options":    map[string]any{"support_chunk_delta": true},
		"support_lazy_fetch_stream": false,
		"recovery_option": map[string]any{
			"is_recovery":            false,
			"req_create_time_sec":    nowMs / 1000,
			"append_sse_event_scene": 0,
		},
		"message_from":                0,
		"shared_app_name":             "",
		"shared_app_id":               "",
		"collect_id":                  "",
		"is_audio":                    false,
		"answer_with_suggest":         false,
		"is_from_click_option":        false,
		"is_from_click_softlink":      false,
		"is_select_text":              false,
		"resend_for_regen":            false,
		"no_replace_for_regen":        false,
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
		"related_deleted_message_ids": map[string]any{},
		"connector_info_list":         []any{},
	}
	body := map[string]any{"client_meta": meta, "messages": messages, "option": option, "chat_ability": map[string]any{}, "user_context": []any{}, "ext": ext}
	option["message_storage_type"] = 0
	init := map[string]any{"need_ack_conversation": true}
	option["conversation_init_option"] = init
	if turn.local != "" {
		meta["local_conversation_id"] = turn.local
		option["conversation_mode"] = 2
		option["aggregate_params"].(map[string]any)["conversation_mode"] = "2"
		init["project_id"] = ""
		option["conversation_init_ext"] = map[string]any{"agent_task_param": string(agentJSON), "model_item_key": m.Key, "mode_id": m.ModeID, "reasoning_effort": strconv.Itoa(effortLevel)}
		raw, _ := json.Marshal(init)
		ext["conversation_init_option"] = string(raw)
		ext["sub_conv_firstmet_type"] = "1"
	}
	if chat.MaxTokens > 0 {
		body["max_tokens"] = chat.MaxTokens
	}
	if chat.MaxCompletionTokens > 0 {
		body["max_completion_tokens"] = chat.MaxCompletionTokens
	}
	return json.Marshal(body)
}

type decodedReply struct {
	Content   *string
	ToolCalls []chatToolCall
}

var fencedJSONRE = regexp.MustCompile("(?s)^```(?:json)?\\s*(.*?)```$")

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
