package main

import (
	"encoding/json"
	"strings"
)

type openaiUsage struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
	TotalTokens      int `json:"total_tokens"`
}

func buildCompletionResponse(modelName string, chat parsedChatRequest, content, reasoning string) ([]byte, *upstreamFailure) {
	decoded, err := decodeReply(content, chat)
	if err != nil {
		if f, ok := err.(*upstreamFailure); ok {
			return nil, f
		}
		return nil, &upstreamFailure{Code: "invalid_response", Message: err.Error(), Status: 502}
	}
	msg := map[string]any{
		"role":    "assistant",
		"content": decoded.Content,
	}
	if reasoning != "" {
		msg["reasoning_content"] = reasoning
	}
	finish := "stop"
	if len(decoded.ToolCalls) > 0 {
		msg["tool_calls"] = decoded.ToolCalls
		finish = "tool_calls"
	}
	promptTokens := estimateTokens(chat.Prompt)
	completionTokens := estimateTokens(content + reasoning)
	payload := map[string]any{
		"id":      "chatcmpl-" + strings.ReplaceAll(newUUID(), "-", ""),
		"object":  "chat.completion",
		"created": nowFunc().Unix(),
		"model":   modelName,
		"choices": []map[string]any{{
			"index":         0,
			"message":       msg,
			"finish_reason": finish,
		}},
		"usage": openaiUsage{
			PromptTokens:     promptTokens,
			CompletionTokens: completionTokens,
			TotalTokens:      promptTokens + completionTokens,
		},
	}
	raw, _ := json.Marshal(payload)
	return raw, nil
}

// streamAnswer converts Doubao SSE deltas into OpenAI chat.completion.chunk SSE
// frames. For requests with tools, reasoning streams immediately while content
// uses a fast-path check on its first non-whitespace token: plain text streams
// immediately, whereas JSON tool-call envelopes buffer until complete.
type streamAnswer struct {
	id           string
	created      int64
	model        string
	chat         parsedChatRequest
	promptTokens int

	mode        string // regular text streams; structured tool batches are atomic
	roleSent    bool
	pendingText strings.Builder
	totalOut    strings.Builder
	said        bool
}

func newStreamAnswer(modelName string, chat parsedChatRequest) *streamAnswer {
	mode := "text"
	if chat.ToolsEnabled || chat.Structured {
		mode = "tool"
	}
	return &streamAnswer{
		id:           "chatcmpl-" + strings.ReplaceAll(newUUID(), "-", ""),
		created:      nowFunc().Unix(),
		model:        modelName,
		chat:         chat,
		promptTokens: estimateTokens(chat.Prompt),
		mode:         mode,
	}
}

func (w *streamAnswer) chunkFrame(delta map[string]any, finish *string, usage *openaiUsage) []byte {
	obj := map[string]any{
		"id":      w.id,
		"object":  "chat.completion.chunk",
		"created": w.created,
		"model":   w.model,
		"choices": []map[string]any{{
			"index":         0,
			"delta":         delta,
			"finish_reason": finish,
		}},
	}
	if usage != nil {
		obj["usage"] = usage
	}
	raw, _ := json.Marshal(obj)
	return append(append([]byte("data: "), raw...), '\n', '\n')
}

func (w *streamAnswer) emitDelta(delta map[string]any) []byte {
	if !w.roleSent {
		delta["role"] = "assistant"
		w.roleSent = true
	}
	w.said = true
	return w.chunkFrame(delta, nil, nil)
}

func (w *streamAnswer) frames(e doubaoEvent) [][]byte {
	var out [][]byte
	// Reasoning never contains tool JSON, so emit it immediately in all modes.
	if e.Reasoning != "" {
		w.totalOut.WriteString(e.Reasoning)
		out = append(out, w.emitDelta(map[string]any{"reasoning_content": e.Reasoning}))
	}
	if e.Content == "" {
		return out
	}

	if w.mode == "tool" {
		w.pendingText.WriteString(e.Content)
	} else {
		w.totalOut.WriteString(e.Content)
		out = append(out, w.emitDelta(map[string]any{"content": e.Content}))
	}
	return out
}

func (w *streamAnswer) finishFrames() ([][]byte, *upstreamFailure) {
	var out [][]byte
	finish := "stop"
	if w.mode == "tool" {
		text := w.pendingText.String()
		w.pendingText.Reset()
		decoded, err := decodeReply(text, w.chat)
		if err != nil {
			if f, ok := err.(*upstreamFailure); ok {
				return nil, f
			}
			return nil, &upstreamFailure{Code: "invalid_response", Message: err.Error(), Status: 502}
		}
		w.totalOut.WriteString(text)
		delta := map[string]any{}
		if decoded.Content != nil && *decoded.Content != "" {
			delta["content"] = *decoded.Content
		}
		if len(decoded.ToolCalls) > 0 {
			indexed := make([]map[string]any, 0, len(decoded.ToolCalls))
			for i, tc := range decoded.ToolCalls {
				indexed = append(indexed, map[string]any{
					"index":    i,
					"id":       tc.ID,
					"type":     tc.Type,
					"function": tc.Function,
				})
			}
			delta["tool_calls"] = indexed
			finish = "tool_calls"
		}
		if len(delta) > 0 {
			out = append(out, w.emitDelta(delta))
		}
	}
	if !w.said {
		return nil, &upstreamFailure{
			Code:    "empty_stream",
			Message: "Doubao Work ended without an answer",
			Status:  502,
		}
	}
	completionTokens := estimateTokens(w.totalOut.String())
	usage := &openaiUsage{
		PromptTokens:     w.promptTokens,
		CompletionTokens: completionTokens,
		TotalTokens:      w.promptTokens + completionTokens,
	}
	out = append(out, w.chunkFrame(map[string]any{}, &finish, usage))
	out = append(out, []byte("data: [DONE]\n\n"))
	return out, nil
}
