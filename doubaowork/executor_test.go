package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func TestLargeHistoryExplicitFailure(t *testing.T) {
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
	if _, err := parseChatRequest(reqBody); err == nil || !strings.Contains(err.Error(), "context_length_exceeded") {
		t.Fatalf("expected explicit error: %v", err)
	}
}

func TestDecodeReplyFailsClosed(t *testing.T) {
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

	// An incomplete batch must not execute.
	truncated := `{"content":"Reading","tool_calls":[{"name":"read_file","arguments":{"path":"b.go"}},{"name":"read_file","arguments":{"path":"cut`
	if _, err := decodeReply(truncated, chat); err == nil {
		t.Fatal("accepted truncated call")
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

func TestExecuteBufferedIgnoresInvalidConversationID(t *testing.T) {
	t.Cleanup(func() {
		clearModelCache()
	})
	clearModelCache()

	c := testCredential()
	credRaw, _ := json.Marshal(c)
	storeList(c.UID, fallbackModels())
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

func TestCleanupOnlyForNewAcknowledgedCompletedConversation(t *testing.T) {
	const ack = "event: SSE_ACK\ndata: {\"ack_client_meta\":{\"conversation_id\":\"38453576668627970\"}}\n\n"
	const text = "event: CHUNK_DELTA\ndata: {\"text\":\"answer\"}\n\n"
	const done = "event: SSE_REPLY_END\ndata: {\"end_type\":3}\n\n"
	const brief = "event: SSE_REPLY_END\ndata: {\"end_type\":1,\"msg_finish_attr\":{\"brief\":\"answer\"}}\n\n"
	const other = "event: FULL_MSG_NOTIFY\ndata: {\"message\":{\"conversation_id\":\"123\"}}\n\n"
	for _, tc := range []struct {
		name, response        string
		wantDelete, wantError bool
	}{
		{"success", ack + text + done, true, false},
		{"echo", strings.Replace(ack, `"conversation_id"`, `"local_conversation_id":"LOCAL","conversation_id"`, 1) + brief, true, false},
		{"delete transport failed", ack + brief, true, false},
		{"read only", ack + brief, false, false},
		{"wrong local id", strings.Replace(ack, `"conversation_id"`, `"local_conversation_id":"local_other","conversation_id"`, 1) + brief, false, false},
		{"message only", other + brief, false, false},
		{"not ack", strings.Replace(ack, "SSE_ACK", "message", 1) + brief, false, false},
		{"untrusted top level", "event: SSE_ACK\ndata: {\"conversation_id\":\"123\"}\n\n" + brief, false, false},
		{"conflict", ack + other + brief, false, false},
		{"conflict in metadata", ack + "event: message\ndata: {\"meta\":{\"conversation_id\":\"456\"}}\n\n" + brief, false, false},
		{"duplicate", ack + ack + brief, false, false},
		{"late", text + ack + done, false, false},
		{"truncated", ack + text, false, true},
		{"empty", ack + done, false, true},
		{"upstream error", ack + text + "event: STREAM_ERROR\ndata: {}\n\n" + done, false, true},
		{"invalid JSON output", ack + text + done, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := testStore(t)
			if tc.name == "read only" {
				if err := configure([]byte("state_dir: " + dir + "\nread_only: true")); err != nil {
					t.Fatal(err)
				}
			}
			c := testCredential()
			cred, _ := json.Marshal(c)
			storeList(c.UID, fallbackModels())
			payload := `{"messages":[{"role":"user","content":"test"}],"conversation_id":"123"}`
			if tc.name == "invalid JSON output" {
				payload = `{"messages":[{"role":"user","content":"test"}],"response_format":{"type":"json_object"}}`
			}
			generations, deletes := 0, 0
			sender := fakeSender(func(r pluginapi.HTTPRequest) (pluginapi.HTTPResponse, error) {
				if strings.HasPrefix(r.URL, webHost+chatCompletionPath+"?") {
					generations++
					var b struct {
						Meta    map[string]any `json:"client_meta"`
						Options map[string]any `json:"option"`
					}
					if json.Unmarshal(r.Body, &b) != nil || b.Meta["conversation_id"] != "" || b.Options["need_create_conversation"] != true {
						t.Fatal("not an isolated conversation")
					}
					local, _ := b.Meta["local_conversation_id"].(string)
					if !strings.HasPrefix(local, "local_") {
						t.Fatal("missing local id")
					}
					return pluginapi.HTTPResponse{StatusCode: 200, Body: []byte(strings.ReplaceAll(tc.response, "LOCAL", local))}, nil
				}
				deletes++
				if generations != 1 || r.Method != "POST" || r.URL != webHost+"/im/conversation/batch_del_user_conv?"+c.webQueryParams().Encode() ||
					!strings.Contains(r.Headers.Get("Cookie"), "sessionid=sess-val-1") || string(r.Body) != `{"cmd":4171,"conversation_id_list":["38453576668627970"],"conversation_type":3}` {
					t.Fatal("wrong cleanup request or credential")
				}
				if tc.name == "delete transport failed" {
					return pluginapi.HTTPResponse{}, errors.New("offline")
				}
				return pluginapi.HTTPResponse{StatusCode: 503}, nil
			})
			r, err := execute(pluginapi.ExecutorRequest{Model: "doubao-auto", StorageJSON: cred, Payload: []byte(payload)}, sender)
			if (err != nil) != tc.wantError || generations != 1 || (deletes == 1) != tc.wantDelete || deletes > 1 || err == nil && !strings.Contains(string(r.Payload), "answer") {
				t.Fatalf("generated=%d deleted=%d err=%v", generations, deletes, err)
			}
		})
	}
}

func TestExecuteStreamingAndCleanup(t *testing.T) {
	t.Cleanup(func() {
		clearModelCache()
		readStreamChunk = readHostStream
		closeHostStreamHook = closeHostStream
		emitStreamFrame = emitStreamChunk
		closeStreamHook = closeStream
		closeStreamErrHook = closeStreamWithError
		openHTTPStream = openUpstreamStream
	})
	clearModelCache()

	c := testCredential()
	credRaw, _ := json.Marshal(c)

	chunks := []hostReadResponse{
		{Payload: []byte("event: SSE_ACK\ndata: {\"ack_client_meta\":{\"conversation_id\":\"38453576668627971\"}}\n\n")},
		{Payload: []byte("event: STREAM_CHUNK\ndata: {\"message_id\":\"m1\",\"patch_op\":[{\"patch_object\":1,\"patch_type\":2,\"patch_value\":{\"content_block\":[{\"block_id\":\"b1\",\"block_type\":10000,\"content\":{\"text_block\":{\"text\":\"Hi \"}}}]}}]}\n\n")},
		{Payload: []byte("event: CHUNK_DELTA\ndata: {\"text\":\"there\"}\n\nevent: SSE_REPLY_END\ndata: {\"end_type\":3}\n\n"), Done: true},
	}
	idx := 0
	var mu sync.Mutex
	var emitted []string
	closedDone := make(chan string, 1)
	released := make(chan struct{}, 1)
	storeList(c.UID, fallbackModels())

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
	closeHostStreamHook = func(string) { released <- struct{}{} }
	emitStreamFrame = func(id string, payload []byte) error {
		mu.Lock()
		emitted = append(emitted, string(payload))
		mu.Unlock()
		return nil
	}
	closeStreamHook = func(id, msg string) { closedDone <- msg }
	closeStreamErrHook = func(id, msg string, err error) { closedDone <- msg }

	deletes := 0
	sender := fakeSender(func(req pluginapi.HTTPRequest) (pluginapi.HTTPResponse, error) {
		deletes++
		if !strings.HasPrefix(req.URL, webHost+deleteConvPath+"?") || !strings.Contains(string(req.Body), `"conversation_id_list":["38453576668627971"]`) ||
			len(emitted) == 0 || emitted[len(emitted)-1] != "data: [DONE]\n\n" || len(closedDone) != 0 {
			t.Error("cleanup must follow the last successful emit and precede host callback release")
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
	case <-released:
	case <-time.After(3 * time.Second):
		t.Fatal("upstream stream not closed")
	}

	mu.Lock()
	joined := strings.Join(emitted, "")
	mu.Unlock()
	if deletes != 1 {
		t.Fatalf("cleanup calls=%d", deletes)
	}
	if !strings.Contains(joined, `"content":"Hi "`) || !strings.Contains(joined, `"content":"there"`) || !strings.Contains(joined, "data: [DONE]") {
		t.Fatalf("unexpected stream output: %s", joined)
	}
}

func TestStreamFailureKeepsConversation(t *testing.T) {
	t.Cleanup(func() {
		readStreamChunk, emitStreamFrame, closeStreamHook, closeStreamErrHook = readHostStream, emitStreamChunk, closeStream, closeStreamWithError
	})
	const sse = "event: SSE_ACK\ndata: {\"ack_client_meta\":{\"conversation_id\":\"12345\"}}\n\nevent: CHUNK_DELTA\ndata: {\"text\":\"ok\"}\n\n"
	const done = "event: SSE_REPLY_END\ndata: {\"end_type\":3}\n\n"
	for _, failure := range []string{"truncated", "emit", "read"} {
		t.Run(failure, func(t *testing.T) {
			p := &streamPump{
				plan: requestPlan{Credential: testCredential(), LocalConversationID: "local_test"}, parser: newDoubaoEvents(), writer: newStreamAnswer("model", parsedChatRequest{}),
				sender: fakeSender(func(pluginapi.HTTPRequest) (pluginapi.HTTPResponse, error) {
					t.Fatal("attempted deletion")
					return pluginapi.HTTPResponse{}, nil
				}),
			}
			readStreamChunk = func(string) (hostReadResponse, error) {
				if failure == "truncated" {
					return hostReadResponse{Payload: []byte(sse), Done: true}, nil
				}
				r := hostReadResponse{Payload: []byte(sse + done), Done: true}
				if failure == "read" {
					return r, errors.New("interrupted")
				}
				return r, nil
			}
			emitStreamFrame = func(_ string, frame []byte) error {
				if failure == "emit" && strings.Contains(string(frame), "[DONE]") {
					return errors.New("closed")
				}
				return nil
			}
			closed := 0
			closeStreamHook = func(string, string) { closed++ }
			closeStreamErrHook = func(string, string, error) { closed++ }
			p.run()
			if closed != 1 {
				t.Fatalf("stream closes=%d", closed)
			}
		})
	}
}

func TestUpstreamErrorClassificationAndCaptchaCooldown(t *testing.T) {
	t.Cleanup(func() {
		nowFunc = time.Now
	})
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

	// Only manual re-authorization can unlock a challenged session.
	fCap := classifyUpstream(403, nil, []byte(`{"code":710022004,"message":"verify","decision":"{\"subtype\":\"semantic_reasoning\"}"}`))
	if fCap.Status != 403 || !fCap.CaptchaChallenge || !fCap.CredentialScoped || fCap.RetryAfter != 300 {
		t.Fatalf("captcha error = %#v", fCap)
	}

	c := testCredential()
	testStore(t)
	observeError(c.UID, fCap.Status)
	now = now.Add(31 * time.Minute)
	raw, _ := json.Marshal(c)
	if _, err := prepareRequest(pluginapi.ExecutorRequest{StorageJSON: raw, Model: "doubao-auto"}, fakeSender(func(pluginapi.HTTPRequest) (pluginapi.HTTPResponse, error) {
		t.Fatal("automatic challenge probe")
		return pluginapi.HTTPResponse{}, nil
	})); statusOf(err) != 403 {
		t.Fatal("manual verification not required")
	}
	restoredLogin(c.UID)
	if guardQuota(c) != nil {
		t.Fatal("new login remained blocked")
	}

	// countTokens returns 501
	if _, err := countTokens(); statusOf(err) != 501 {
		t.Fatalf("countTokens status = %d, want 501", statusOf(err))
	}
}
