package main

import (
	"encoding/json"
	"errors"
	"strings"
)

// Adapted from yyydsz/doubao2api internal/doubao/tools.go (MIT).
// Unlike the gateway we do not repair incomplete JSON, cut schemas, or run tools.
// Validate both sides of tool exchanges before serializing any of the history.
func validateTurns(msgs []normalizedMessage, tools []chatToolDef, choice any, named string, required bool) error {
	declared := map[string]bool{}
	for _, tool := range tools {
		name := tool.Function.Name
		if (tool.Type != "function" && tool.Type != "") || !functionName.MatchString(name) || declared[name] {
			return errors.New("invalid or duplicate function definition")
		}
		declared[name] = true
	}
	if s, ok := choice.(string); ok {
		if s != "auto" && s != "none" && s != "required" {
			return errors.New("unsupported tool_choice")
		}
	} else if named == "" {
		return errors.New("invalid named tool_choice")
	}
	if (named != "" && !declared[named]) || (required && len(tools) == 0) {
		return errors.New("tool_choice requires a declared tool")
	}
	pending := map[string]bool{}
	seen := map[string]bool{}
	for _, m := range msgs {
		if m.Role == "tool" {
			if !pending[m.ToolCallID] || len(m.ToolCalls) != 0 {
				return errors.New("unmatched or duplicate tool result")
			}
			delete(pending, m.ToolCallID)
			continue
		}
		if len(pending) != 0 {
			return errors.New("missing tool result before next message")
		}
		for _, call := range m.ToolCalls {
			if m.Role != "assistant" || !functionCallID.MatchString(call.ID) || seen[call.ID] || !functionName.MatchString(call.Function.Name) || !validArguments(call.Function.Arguments) {
				return errors.New("invalid assistant tool history")
			}
			seen[call.ID] = true
			pending[call.ID] = true
		}
	}
	if len(pending) != 0 {
		return errors.New("incomplete tool results")
	}
	return nil
}

func objectJSON(s string) bool {
	return strings.HasPrefix(strings.TrimSpace(s), "{") && json.Valid([]byte(s))
}

// Text, including examples of tool markup, never issues a tool call.
func decodeReply(text string, chat parsedChatRequest, calls []chatToolCall) (decodedReply, error) {
	if err := chat.checkCalls(calls); err != nil {
		return decodedReply{}, err
	}
	return validateStructuredReply(decodedReply{Content: stringPtrOrNil(text), ToolCalls: calls}, chat, len(calls) > 0)
}
