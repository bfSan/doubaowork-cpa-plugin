package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func TestWorkTaskWithLargeToolCatalog(t *testing.T) {
	dir := testStore(t)
	c := testCredential()
	cred, _ := json.Marshal(c)
	storeList(c.UID, fallbackModels())
	tools := make([]chatToolDef, 132)
	for i := range tools {
		tools[i].Type = "function"
		tools[i].Function.Name = fmt.Sprintf("fixture_%d", i)
		tools[i].Function.Description = strings.Repeat("例", 360)
		tools[i].Function.Parameters = json.RawMessage(`{"type":"object","properties":{}}`)
	}
	input := func(text string) []byte {
		body, _ := json.Marshal(map[string]any{"stream": true, "tools": tools, "messages": []map[string]string{{"role": "user", "content": text}}})
		return body
	}
	const end = "-end-history"
	base, err := parseChatRequest(input(end))
	if err != nil {
		t.Fatal(err)
	}
	req := pluginapi.ExecutorRequest{StorageJSON: cred, Model: "doubao-auto"}
	for _, size := range []int{199172, 201440, defaultPromptKiB * 1024} {
		history := strings.Repeat("x", size-base.inputBytes()) + end
		req.Payload = input(history)
		chat, err := parseChatRequest(req.Payload)
		if err != nil || chat.inputBytes() != size || chat.Messages[0].Content != history || len(chat.Functions) != 132 {
			t.Fatal("truncated input", err)
		}
		if _, err = prepareRequest(req, nil); statusOf(err) != 400 || !strings.Contains(err.Error(), "Work accepts") {
			t.Fatal("catalog was not rejected", err)
		}
	}
	req.Payload = input(strings.Repeat("x", defaultPromptKiB*1024+1-base.inputBytes()) + end)
	if _, err := prepareRequest(req, nil); err == nil || !strings.Contains(err.Error(), "context_length_exceeded") {
		t.Fatal("accepted one byte over limit")
	}
	if err := configure([]byte("state_dir: " + dir + "\nmax_prompt_kib: 192")); err != nil {
		t.Fatal(err)
	}
	req.Payload = input(strings.Repeat("x", 201440-base.inputBytes()) + end)
	if _, err := prepareRequest(req, nil); err == nil || !strings.Contains(err.Error(), "196608 bytes") || !strings.Contains(err.Error(), "reduce tools") {
		t.Fatalf("custom cap not enforced: %v", err)
	}
}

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

func TestTextCannotIssueToolCalls(t *testing.T) {
	for _, text := range []string{goodCall, `{"tool_calls":[{"name":"read_file","arguments":{}}]}`, `{"tool_calls":[`} {
		r, e := decodeReply(text, parsedChatRequest{}, nil)
		if e != nil || len(r.ToolCalls) != 0 || r.Content == nil || *r.Content != text {
			t.Fatal("text reply interpreted as a tool command")
		}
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
	if p.cursor.id != "conv-123" || !p.finished {
		t.Fatalf("conv=%q finished=%v", p.cursor.id, p.finished)
	}
	if reasoning.String() != "Thinking..." || content.String() != "Hello world" {
		t.Fatalf("reasoning=%q content=%q", reasoning.String(), content.String())
	}
}

func TestExecuteBufferedWork(t *testing.T) {
	req := chatFixture(t)
	resp, err := execute(req, fakeSender(func(r pluginapi.HTTPRequest) (pluginapi.HTTPResponse, error) {
		b := inspectWire(t, r)
		reply := strings.Replace(nativeReply(b.Meta.Local, b.Messages[0].Local, 1, 2), "answer", "PONG", 1)
		return pluginapi.HTTPResponse{StatusCode: 200, Headers: http.Header{"Content-Type": {"text/event-stream"}}, Body: []byte(reply)}, nil
	}))
	if err != nil {
		t.Fatal(err)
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

func TestExecuteStreamingWithoutCleanup(t *testing.T) {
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

	req := chatFixture(t)
	chunks := []hostReadResponse{
		{Payload: []byte("event: SSE_ACK\ndata: {\"ack_client_meta\":{\"conversation_id\":\"0\"}}\n\n")},
		{Payload: []byte("event: STREAM_CHUNK\ndata: {\"message_id\":\"m1\",\"patch_op\":[{\"patch_object\":1,\"patch_type\":2,\"patch_value\":{\"content_block\":[{\"block_id\":\"b1\",\"block_type\":10000,\"content\":{\"text_block\":{\"text\":\"Hi \"}}}]}}]}\n\n")},
		{Payload: []byte("event: CHUNK_DELTA\ndata: {\"text\":\"there\"}\n\nevent: SSE_REPLY_END\ndata: {\"end_type\":3}\n\n"), Done: true},
	}
	idx := 0
	var mu sync.Mutex
	var emitted []string
	closedDone := make(chan string, 1)
	released := make(chan struct{}, 1)
	openHTTPStream = func(plan requestPlan, callbackID string) (hostStreamResponse, error) {
		chunks[0].Payload = []byte(strings.TrimSuffix(nativeReply(plan.Turn.local, plan.Turn.queries[0], 1, 2), genText+genEnd))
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

	sender := fakeSender(func(pluginapi.HTTPRequest) (pluginapi.HTTPResponse, error) {
		t.Error("unexpected second HTTP call")
		return pluginapi.HTTPResponse{}, errors.New("unexpected request")
	})

	req.Payload = []byte(`{"stream":true,` + firstTurn[1:])
	if _, err := executeStream(req, "cb-1", "down-1", sender); err != nil {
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
	if !strings.Contains(joined, `"content":"Hi "`) || !strings.Contains(joined, `"content":"there"`) || !strings.Contains(joined, "data: [DONE]") {
		t.Fatalf("unexpected stream output: %s", joined)
	}
}

func TestStreamFailureStopsDelivery(t *testing.T) {
	t.Cleanup(func() {
		readStreamChunk, emitStreamFrame, closeStreamHook, closeStreamErrHook = readHostStream, emitStreamChunk, closeStream, closeStreamWithError
	})
	const sse = "event: SSE_ACK\ndata: {\"ack_client_meta\":{\"conversation_id\":\"12345\"}}\n\nevent: CHUNK_DELTA\ndata: {\"text\":\"ok\"}\n\n"
	const done = "event: SSE_REPLY_END\ndata: {\"end_type\":3}\n\n"
	for _, failure := range []string{"truncated", "emit", "read"} {
		t.Run(failure, func(t *testing.T) {
			p := &streamPump{
				plan: requestPlan{Credential: testCredential()}, parser: newDoubaoEvents(), writer: newStreamAnswer("model", parsedChatRequest{}),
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
