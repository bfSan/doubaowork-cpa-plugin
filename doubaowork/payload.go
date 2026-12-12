package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"unicode"

	"github.com/bfSan/doubaowork-cpa-plugin/doubaowork/internal/vision"
)

// Transmitted input and model context have different limits.
const maxPromptBytes = 192 * 1024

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
	Tools             []chatToolDef
	ToolsEnabled      bool
	ToolChoice        any
	ToolChoiceName    string
	ToolChoiceReq     bool
	ParallelToolCalls bool
	Structured        bool
	JSONObject        bool
	HasImageInput     bool
	Images            []vision.UploadedImage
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
		if err := json.Unmarshal(in.ToolChoice, &toolChoice); err != nil {
			return parsedChatRequest{}, errors.New("invalid tool_choice")
		}
		switch choice := toolChoice.(type) {
		case string:
			toolChoiceNone = choice == "none"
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
	if len(conversation) == 0 {
		return parsedChatRequest{}, errors.New("conversation is required")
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
	prompt := preamble.String() + string(fullJSON) + suffix
	if len(prompt) > maxPromptBytes {
		return parsedChatRequest{}, contextSizeError(len(prompt))
	}
	if err := validateTurns(conversation, in.Tools, toolChoice, toolChoiceName, toolChoiceReq); err != nil {
		return parsedChatRequest{}, err
	}
	return parsedChatRequest{
		Model:             strings.TrimSpace(in.Model),
		Stream:            in.Stream,
		ReasoningEffort:   parseReasoningEffortRaw(in.ReasoningEffort),
		Prompt:            prompt,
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
	switch role {
	case "user", "assistant", "tool", "system", "developer":
	default:
		return normalizedMessage{}, false, errors.New("missing or unsupported role")
	}
	if role != "assistant" && len(msg.ToolCalls) > 0 || role != "tool" && msg.ToolCallID != "" {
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
			"agent_mode":               1,
			"need_deep_think":          m.ItemID,
			"conversation_mode":        2,
			"conversation_init_option": map[string]any{"need_ack_conversation": true},
			"conversation_init_ext": map[string]any{
				"model_item_key":   m.Key,
				"mode_id":          m.ModeID,
				"reasoning_effort": strconv.Itoa(effortLevel),
			},
			"ext": map[string]any{"agent_mode": "1", "is_finish": "1", "use_deep_think": strconv.Itoa(m.ItemID), "conversation_init_option": `{"need_ack_conversation":true}`},
			"model_config": map[string]any{
				"model_item_key":     m.Key,
				"model_extra_params": extra,
				"reasoning_effort":   effortLevel,
			},
			"aggregate_params": map[string]any{
				"mention_skill_list": "[]", "mention_plugin_list": "[]", "mention_ext": "[{}]",
				"conversation_mode": "2",
				"mode_id":           m.ModeID,
				"model_item_key":    m.Key,
				"agent_mode":        "1",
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
			"is_finish":  "1",
			"agent_mode": "1", "sub_conv_firstmet_type": "1", "conversation_init_option": `{"project_id":"","need_ack_conversation":true}`,
			"use_deep_think": strconv.Itoa(m.ItemID),
		},
	}
	if len(chat.Images) > 0 {
		msg := body["messages"].([]map[string]any)[0]
		atts := make([]any, 0, len(chat.Images))
		for _, img := range chat.Images {
			atts = append(atts, img.Attachment())
		}
		block := map[string]any{"block_type": 10052, "block_id": newUUID(), "parent_id": "", "meta_info": []any{}, "extra_info": map[string]any{}, "append_fields": []any{}, "content": map[string]any{"attachment_block": map[string]any{"attachments": atts}, "pc_event_block": ""}}
		msg["content_block"] = append([]map[string]any{block}, msg["content_block"].([]map[string]any)...)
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
