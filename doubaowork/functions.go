package main

import (
	"encoding/json"
	"regexp"
	"strings"
)

var functionName = regexp.MustCompile(`^[a-zA-Z0-9_.:/-]{1,128}$`)
var functionCallID = regexp.MustCompile(`^[a-zA-Z0-9_.:-]{1,160}$`)

// Tool calls are response data for this request only. No cross-request
// approvals, execution, callback registration or persistent tool state.
func (chat parsedChatRequest) checkCalls(calls []chatToolCall) *upstreamFailure {
	if len(calls) == 0 {
		if chat.Required {
			return &upstreamFailure{Status: 502, Code: "tool_call_missing", Message: "Upstream did not return the required structured tool call"}
		}
		return nil
	}
	bad := &upstreamFailure{Status: 502, Code: "invalid_tool_call", Message: "Upstream returned an invalid or undeclared tool call"}
	if chat.Parallel != nil && !*chat.Parallel && len(calls) > 1 {
		return bad
	}
	seen := map[string]bool{}
	for _, call := range calls {
		fn := call.Function
		required, ok := chat.Functions[fn.Name]
		if !ok || call.Type != "function" || !functionCallID.MatchString(call.ID) || seen[call.ID] || (chat.Named != "" && fn.Name != chat.Named) || !validArguments(fn.Arguments) {
			return bad
		}
		seen[call.ID] = true
		var fields map[string]json.RawMessage
		if len(required) > 0 && json.Unmarshal([]byte(fn.Arguments), &fields) != nil {
			return bad
		}
		for _, k := range required {
			if _, ok := fields[k]; !ok {
				return bad
			}
		}
	}
	return nil
}

// Check duplicate keys without re-encoding arguments or rounding large numbers.
func validArguments(s string) bool {
	if len(s) > 32<<10 || !objectJSON(s) {
		return false
	}
	d := json.NewDecoder(strings.NewReader(s))
	d.UseNumber()
	var read func(int) bool
	read = func(depth int) bool {
		if depth > 48 {
			return false
		}
		tok, err := d.Token()
		if err != nil {
			return false
		}
		if tok != json.Delim('{') && tok != json.Delim('[') {
			return true
		}
		seen := map[string]bool{}
		for d.More() {
			if tok == json.Delim('{') {
				key, _ := d.Token()
				k, ok := key.(string)
				if !ok || seen[k] {
					return false
				}
				seen[k] = true
			}
			if !read(depth + 1) {
				return false
			}
		}
		_, err = d.Token()
		return err == nil
	}
	return read(0)
}
