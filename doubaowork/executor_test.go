package main

import (
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func TestPromptFlatteningAndCompaction(t *testing.T) {
	bigText := strings.Repeat("豆包工作长上下文测试数据", 8000)
	reqBody, _ := json.Marshal(map[string]any{
		"model": "doubao-seed-lite-7b",
		"messages": []map[string]any{
			{"role": "system", "content": "Be concise."},
			{"role": "user", "content": bigText},
			{"role": "assistant", "content": "ok"},
			{"role": "user", "content": "final question"},
		},
		"tools": []map[string]any{{
			"type": "function",
			"function": map[string]any{
				"name":        "get_weather",
				"description": "Lookup weather",
				"parameters":  map[string]any{"type": "object", "properties": map[string]any{"city": map[string]any{"type": "string"}}},
			},
		}},
		"tool_choice": "auto",
	})
	parsed, err := parseChatRequest(reqBody)
	if err != nil {
		t.Fatalf("parseChatRequest error: %v", err)
	}
	if !parsed.PromptTruncated {
		t.Fatal("expected oversized prompt to trigger progressive compaction")
	}
	if len(parsed.Prompt) > maxPromptBytes {
		t.Fatalf("compacted prompt len = %d > %d", len(parsed.Prompt), maxPromptBytes)
	}
	if !strings.Contains(parsed.Prompt, "final question") || !strings.Contains(parsed.Prompt, "get_weather") {
		t.Fatal("compacted prompt dropped latest message or tool name")
	}
}

func TestDecodeReplyAndSalvage(t *testing.T) {
	var tool chatToolDef
	tool.Type = "function"
	tool.Function.Name = "read_file"
	chat := parsedChatRequest{
		Tools:             []chatToolDef{tool},
		ToolsEnabled:      true,
		ToolChoice:        "auto",
		ParallelToolCalls: true,
	}

	// Normal fenced tool call JSON
	reply, err := decodeReply("```json\n{\"content\":\"Checking\",\"tool_calls\":[{\"name\":\"read_file\",\"arguments\":{\"path\":\"a.go\"}}]}\n```", chat)
	if err != nil || len(reply.ToolCalls) != 1 || reply.ToolCalls[0].Function.Name != "read_file" {
		t.Fatalf("fenced decode = %#v, err=%v", reply, err)
	}

	// Truncated tool JSON salvages first complete call
	truncated := `{"content":"Reading","tool_calls":[{"name":"read_file","arguments":{"path":"b.go"}},{"name":"read_file","arguments":{"path":"cut`
	salvaged, err := decodeReply(truncated, chat)
	if err != nil || len(salvaged.ToolCalls) != 1 || !strings.Contains(salvaged.ToolCalls[0].Function.Arguments, "b.go") {
		t.Fatalf("salvaged = %#v, err=%v", salvaged, err)
	}

	// Undeclared tool rejected
	if _, err := decodeReply(`{"content":"","tool_calls":[{"name":"evil_tool","arguments":{}}]}`, chat); err == nil {
		t.Fatal("expected error for undeclared tool")
	}

	// Required tool missing rejected
	reqChat := chat
	reqChat.ToolChoiceReq = true
	if _, err := decodeReply("Just plain text", reqChat); err == nil {
		t.Fatal("expected error when tool_choice=required returns plain text")
	}
}

func TestDoubaoSSEParser(t *testing.T) {
	raw := strings.Join([]string{
		"event: SSE_ACK\r\ndata: {\"ack_client_meta\":{\"conversation_id\":\"conv-123\"}}\r\n\r\n",
		"event: STREAM_CHUNK\r\ndata: {\"message_id\":\"m1\",\"patch_op\":[{\"patch_object\":1,\"patch_type\":2,\"patch_value\":{\"content_block\":[{\"block_id\":\"b_think\",\"block_type\":10040,\"content\":{\"text_block\":{\"text\":\"Think\"}}}]}}]}\r\n\r\n",
		"event: CHUNK_DELTA\r\ndata: {\"text\":\"ing...\"}\r\n\r\n",
		"event: STREAM_CHUNK\r\ndata: {\"message_id\":\"m1\",\"patch_op\":[{\"patch_object\":1,\"patch_type\":2,\"patch_value\":{\"content_block\":[{\"block_id\":\"b_ans\",\"block_type\":10000,\"content\":{\"text_block\":{\"text\":\"Hello \"}}}]}}]}\r\n\r\n",
		"event: STREAM_CHUNK\r\ndata: {\"message_id\":\"m1\",\"patch_op\":[{\"patch_object\":1,\"patch_type\":1,\"patch_value\":{\"content_block\":[{\"block_id\":\"b_ans\",\"block_type\":10000,\"content\":{\"text_block\":{\"text\":\"world\"}}}]}}]}\r\n\r\n",
		"event: SSE_REPLY_END\r\ndata: {\"end_type\":3}\r\n\r\n",
	}, "")

	p := newDoubaoEvents()
	events := append(p.feed([]byte(raw)), p.flush()...)
	var content, reasoning strings.Builder
	for _, e := range events {
		if e.Err != nil {
			t.Fatalf("unexpected error event: %v", e.Err)
		}
		content.WriteString(e.Content)
		reasoning.WriteString(e.Reasoning)
	}
	if p.conversationID != "conv-123" || !p.finished {
		t.Fatalf("conv=%q finished=%v", p.conversationID, p.finished)
	}
	if reasoning.String() != "Thinking..." || content.String() != "Hello world" {
		t.Fatalf("reasoning=%q content=%q", reasoning.String(), content.String())
	}
}

func TestExecuteBufferedAndEphemeralCleanup(t *testing.T) {
	t.Cleanup(func() {
		clearModelCache()
		clearCaptchaChallenges()
	})
	clearModelCache()
	clearCaptchaChallenges()

	c := testCredential()
	credRaw, _ := json.Marshal(c)
	deletedConv := ""
	sender := fakeSender(func(req pluginapi.HTTPRequest) (pluginapi.HTTPResponse, error) {
		switch {
		case strings.Contains(req.URL, briefListPath):
			return pluginapi.HTTPResponse{StatusCode: 500}, nil
		case strings.Contains(req.URL, chatCompletionPath):
			sse := "event: SSE_ACK\ndata: {\"ack_client_meta\":{\"conversation_id\":\"conv-del-1\"}}\n\n" +
				"event: STREAM_CHUNK\ndata: {\"message_id\":\"m1\",\"patch_op\":[{\"patch_object\":1,\"patch_type\":2,\"patch_value\":{\"content_block\":[{\"block_id\":\"b1\",\"block_type\":10000,\"content\":{\"text_block\":{\"text\":\"PONG\"}}}]}}]}\n\n" +
				"event: SSE_REPLY_END\ndata: {\"end_type\":3}\n\n"
			return pluginapi.HTTPResponse{
				StatusCode: 200,
				Headers:    http.Header{"Content-Type": {"text/event-stream"}},
				Body:       []byte(sse),
			}, nil
		case strings.Contains(req.URL, chatPagePath):
			return pluginapi.HTTPResponse{StatusCode: 500}, nil
		case strings.Contains(req.URL, deleteConvPath):
			var body struct {
				Cmd  int      `json:"cmd"`
				Type int      `json:"conversation_type"`
				IDs  []string `json:"conversation_id_list"`
			}
			_ = json.Unmarshal(req.Body, &body)
			if body.Cmd == 4171 && body.Type == 3 && len(body.IDs) == 1 {
				deletedConv = body.IDs[0]
			}
			return pluginapi.HTTPResponse{StatusCode: 200, Body: []byte(`{"status_code":0}`)}, nil
		default:
			t.Fatalf("unexpected request: %s", req.URL)
			return pluginapi.HTTPResponse{}, nil
		}
	})

	payload, _ := json.Marshal(map[string]any{
		"model":    "doubao-seed-lite-7b",
		"messages": []map[string]any{{"role": "user", "content": "Reply PONG"}},
	})
	resp, err := execute(pluginapi.ExecutorRequest{
		AuthID:      "auth-1",
		Model:       "doubao-seed-lite-7b",
		Payload:     payload,
		StorageJSON: credRaw,
	}, sender)
	if err != nil {
		t.Fatalf("execute error: %v", err)
	}
	if deletedConv != "conv-del-1" {
		t.Fatalf("ephemeral conversation not deleted: %q", deletedConv)
	}
	var out struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
			FinishReason string `json:"finish_reason"`
		} `json:"choices"`
		Usage openaiUsage `json:"usage"`
	}
	if err := json.Unmarshal(resp.Payload, &out); err != nil {
		t.Fatal(err)
	}
	if len(out.Choices) != 1 || out.Choices[0].Message.Content != "PONG" || out.Choices[0].FinishReason != "stop" || out.Usage.TotalTokens == 0 {
		t.Fatalf("unexpected completion: %s", string(resp.Payload))
	}
}

func TestExecuteStreamingAndCleanup(t *testing.T) {
	t.Cleanup(func() {
		clearModelCache()
		clearCaptchaChallenges()
		readStreamChunk = readHostStream
		closeHostStreamHook = closeHostStream
		emitStreamFrame = emitStreamChunk
		closeStreamHook = closeStream
		closeStreamErrHook = closeStreamWithError
		openHTTPStream = openUpstreamStream
	})
	clearModelCache()
	clearCaptchaChallenges()

	c := testCredential()
	credRaw, _ := json.Marshal(c)

	chunks := []hostReadResponse{
		{Payload: []byte("event: SSE_ACK\ndata: {\"ack_client_meta\":{\"conversation_id\":\"conv-stream-1\"}}\n\n")},
		{Payload: []byte("event: STREAM_CHUNK\ndata: {\"message_id\":\"m1\",\"patch_op\":[{\"patch_object\":1,\"patch_type\":2,\"patch_value\":{\"content_block\":[{\"block_id\":\"b1\",\"block_type\":10000,\"content\":{\"text_block\":{\"text\":\"Hi \"}}}]}}]}\n\n")},
		{Payload: []byte("event: CHUNK_DELTA\ndata: {\"text\":\"there\"}\n\nevent: SSE_REPLY_END\ndata: {\"end_type\":3}\n\n"), Done: true},
	}
	idx := 0
	var mu sync.Mutex
	var emitted []string
	closedDone := make(chan string, 1)
	deletedDone := make(chan string, 1)

	openHTTPStream = func(plan requestPlan, callbackID string) (hostStreamResponse, error) {
		return hostStreamResponse{
			StatusCode: 200,
			Headers:    http.Header{"Content-Type": {"text/event-stream"}},
			StreamID:   "up-1",
		}, nil
	}
	readStreamChunk = func(id string) (hostReadResponse, error) {
		mu.Lock()
		defer mu.Unlock()
		if idx >= len(chunks) {
			return hostReadResponse{Done: true}, nil
		}
		ch := chunks[idx]
		idx++
		return ch, nil
	}
	closeHostStreamHook = func(string) {}
	emitStreamFrame = func(id string, payload []byte) error {
		mu.Lock()
		emitted = append(emitted, string(payload))
		mu.Unlock()
		return nil
	}
	closeStreamHook = func(id, msg string) { closedDone <- msg }
	closeStreamErrHook = func(id, msg string, err error) { closedDone <- msg }

	sender := fakeSender(func(req pluginapi.HTTPRequest) (pluginapi.HTTPResponse, error) {
		if strings.Contains(req.URL, deleteConvPath) {
			deletedDone <- string(req.Body)
			return pluginapi.HTTPResponse{StatusCode: 200, Body: []byte(`{"status_code":0}`)}, nil
		}
		return pluginapi.HTTPResponse{StatusCode: 500}, nil
	})

	payload, _ := json.Marshal(map[string]any{
		"model":    "doubao-seed-lite-7b",
		"stream":   true,
		"messages": []map[string]any{{"role": "user", "content": "Say hi"}},
	})
	if _, err := executeStream(pluginapi.ExecutorRequest{
		AuthID:      "auth-stream",
		Model:       "doubao-seed-lite-7b",
		Payload:     payload,
		StorageJSON: credRaw,
	}, "cb-1", "down-1", sender); err != nil {
		t.Fatalf("executeStream error: %v", err)
	}

	select {
	case msg := <-closedDone:
		if msg != "" {
			t.Fatalf("stream closed with error: %s", msg)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for stream close")
	}
	select {
	case delBody := <-deletedDone:
		if !strings.Contains(delBody, "conv-stream-1") {
			t.Fatalf("unexpected delete body: %s", delBody)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for conversation cleanup")
	}

	mu.Lock()
	joined := strings.Join(emitted, "")
	mu.Unlock()
	if !strings.Contains(joined, `"content":"Hi "`) || !strings.Contains(joined, `"content":"there"`) || !strings.Contains(joined, "data: [DONE]") {
		t.Fatalf("unexpected stream output: %s", joined)
	}
}

func TestUpstreamErrorClassificationAndCaptchaCooldown(t *testing.T) {
	t.Cleanup(func() {
		clearCaptchaChallenges()
		nowFunc = time.Now
	})
	clearCaptchaChallenges()
	now := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)
	nowFunc = func() time.Time { return now }

	// 710012004 rate limit -> 429, credential-scoped, RetryAfterSeconds >= 15
	fRate := classifyUpstream(429, nil, []byte(`{"code":710012004,"message":"too fast"}`))
	errRate := decisionError(fRate).(*pluginabi.Error)
	if errRate.HTTPStatus != 429 || !errRate.CredentialScoped || errRate.RetryAfterSeconds < 15 {
		t.Fatalf("rate error = %#v", errRate)
	}

	// 710012001 expired -> 401
	fAuth := classifyUpstream(200, nil, []byte(`{"error_code":710012001,"error_msg":"login invalid"}`))
	if fAuth.Status != 401 || fAuth.Code != "reauth_required" {
		t.Fatalf("auth error = %#v", fAuth)
	}

	// 710022004 captcha -> 403, cooldown, then clears when read-only launch succeeds
	fCap := classifyUpstream(403, nil, []byte(`{"code":710022004,"message":"verify","decision":"{\"subtype\":\"semantic_reasoning\"}"}`))
	if fCap.Status != 403 || !fCap.CaptchaChallenge || !fCap.CredentialScoped || fCap.RetryAfter != 300 {
		t.Fatalf("captcha error = %#v", fCap)
	}

	c := testCredential()
	noteCaptchaChallenge("auth-cap")
	failLaunch := fakeSender(func(pluginapi.HTTPRequest) (pluginapi.HTTPResponse, error) {
		return pluginapi.HTTPResponse{StatusCode: 403}, nil
	})
	if err := checkCaptchaCooldown("auth-cap", failLaunch, c); err == nil {
		t.Fatal("expected cooldown error while launch probe fails")
	}

	// Advance 31s so next probe runs and clears cooldown when launch returns 200.
	now = now.Add(31 * time.Second)
	okLaunch := fakeSender(func(pluginapi.HTTPRequest) (pluginapi.HTTPResponse, error) {
		return pluginapi.HTTPResponse{StatusCode: 200, Body: []byte(`{"code":0,"data":{"assistant_bot_id":"7338286299411103781"}}`)}, nil
	})
	if err := checkCaptchaCooldown("auth-cap", okLaunch, c); err != nil {
		t.Fatalf("expected cooldown to clear after launch probe succeeded: %v", err)
	}

	// countTokens returns 501
	if _, err := countTokens(); statusOf(err) != 501 {
		t.Fatalf("countTokens status = %d, want 501", statusOf(err))
	}
}
