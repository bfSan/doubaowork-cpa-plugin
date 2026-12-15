package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

type mockStreamPipe struct {
	ch     chan hostReadResponse
	closed chan struct{}
	once   sync.Once
}

func newMockStreamPipe() *mockStreamPipe {
	return &mockStreamPipe{
		ch:     make(chan hostReadResponse, 64),
		closed: make(chan struct{}),
	}
}

func (p *mockStreamPipe) send(data string) {
	select {
	case p.ch <- hostReadResponse{Payload: []byte(data)}:
	case <-p.closed:
	}
}

func (p *mockStreamPipe) end() {
	select {
	case p.ch <- hostReadResponse{Done: true}:
	case <-p.closed:
	}
}

func (p *mockStreamPipe) close() {
	p.once.Do(func() { close(p.closed) })
}

func (p *mockStreamPipe) read() (hostReadResponse, error) {
	select {
	case r := <-p.ch:
		return r, nil
	case <-p.closed:
		return hostReadResponse{}, fmt.Errorf("stream closed")
	}
}

type mockNativeEnv struct {
	t         *testing.T
	mu        sync.Mutex
	nextID    int
	pipes     map[string]*mockStreamPipe
	closedIDs map[string]bool
	uploads   []map[string]any
	cmdAcks   []map[string]any
	deletes   []pluginapi.HTTPRequest
	compReqs  []pluginapi.HTTPRequest
	asyncReqs []pluginapi.HTTPRequest
	sideReqs  []pluginapi.HTTPRequest

	onOpen func(req pluginapi.HTTPRequest, pipe *mockStreamPipe) (int, http.Header)
	onHTTP func(req pluginapi.HTTPRequest) (pluginapi.HTTPResponse, error)
}

func newMockNativeEnv(t *testing.T) *mockNativeEnv {
	t.Helper()
	dir := testStore(t)
	if err := configure([]byte("state_dir: " + dir + "\nnative_tools: true\nmax_prompt_kib: 512\n")); err != nil {
		t.Fatal(err)
	}
	c := testCredential()
	storeList(c.UID, fallbackModels())

	env := &mockNativeEnv{
		t:         t,
		pipes:     map[string]*mockStreamPipe{},
		closedIDs: map[string]bool{},
	}

	origOpen := openPersistentStream
	origBG := doBackgroundHTTP
	origRead := readStreamChunk
	origClose := closeHostStreamHook
	origEmit := emitStreamFrame
	origStreamClose := closeStreamHook
	origStreamErr := closeStreamErrHook

	openPersistentStream = func(req pluginapi.HTTPRequest) (hostStreamResponse, error) {
		pipe := newMockStreamPipe()
		env.mu.Lock()
		env.nextID++
		id := fmt.Sprintf("mock-stream-%d", env.nextID)
		env.pipes[id] = pipe
		switch {
		case strings.Contains(req.URL, toolLocalStreamPath):
			env.sideReqs = append(env.sideReqs, req)
		case strings.Contains(req.URL, asyncChunkStreamPath):
			env.asyncReqs = append(env.asyncReqs, req)
		case strings.Contains(req.URL, chatCompletionPath):
			env.compReqs = append(env.compReqs, req)
		}
		env.mu.Unlock()
		status := 200
		hdr := http.Header{"Content-Type": {"text/event-stream"}}
		if env.onOpen != nil {
			status, hdr = env.onOpen(req, pipe)
		}
		return hostStreamResponse{StatusCode: status, Headers: hdr, StreamID: id}, nil
	}

	doBackgroundHTTP = func(req pluginapi.HTTPRequest) (pluginapi.HTTPResponse, error) {
		return env.handleHTTP(req)
	}

	readStreamChunk = func(id string) (hostReadResponse, error) {
		env.mu.Lock()
		pipe := env.pipes[id]
		env.mu.Unlock()
		if pipe == nil {
			return hostReadResponse{}, fmt.Errorf("unknown stream %s", id)
		}
		return pipe.read()
	}

	closeHostStreamHook = func(id string) {
		env.mu.Lock()
		pipe := env.pipes[id]
		env.closedIDs[id] = true
		env.mu.Unlock()
		if pipe != nil {
			pipe.close()
		}
	}

	t.Cleanup(func() {
		resetNativeSessions()
		openPersistentStream = origOpen
		doBackgroundHTTP = origBG
		readStreamChunk = origRead
		closeHostStreamHook = origClose
		emitStreamFrame = origEmit
		closeStreamHook = origStreamClose
		closeStreamErrHook = origStreamErr
		clearModelCache()
		_ = configure(nil)
	})
	return env
}

func (e *mockNativeEnv) handleHTTP(req pluginapi.HTTPRequest) (pluginapi.HTTPResponse, error) {
	if strings.Contains(req.URL, toolLocalUploadPath) {
		var body map[string]any
		_ = json.Unmarshal(req.Body, &body)
		e.mu.Lock()
		e.uploads = append(e.uploads, body)
		e.mu.Unlock()
	}
	if strings.Contains(req.URL, toolLocalCmdResultPath) {
		var body map[string]any
		_ = json.Unmarshal(req.Body, &body)
		e.mu.Lock()
		e.cmdAcks = append(e.cmdAcks, body)
		e.mu.Unlock()
	}
	if strings.Contains(req.URL, deleteConvPath) {
		e.mu.Lock()
		e.deletes = append(e.deletes, req)
		e.mu.Unlock()
		if e.onHTTP != nil {
			return e.onHTTP(req)
		}
		var body struct {
			Sequence string `json:"sequence_id"`
			Uplink   struct {
				Del struct {
					IDs []string `json:"conversation_id"`
				} `json:"batch_delete_user_conversation_uplink_body"`
			} `json:"uplink_body"`
		}
		_ = json.Unmarshal(req.Body, &body)
		res := map[string]bool{}
		for _, id := range body.Uplink.Del.IDs {
			res[id] = true
		}
		out, _ := json.Marshal(map[string]any{
			"status_code": 0,
			"sequence_id": body.Sequence,
			"downlink_body": map[string]any{
				"batch_delete_user_conversation_downlink_body": map[string]any{"result": res},
			},
		})
		return pluginapi.HTTPResponse{StatusCode: 200, Body: out}, nil
	}
	if e.onHTTP != nil {
		return e.onHTTP(req)
	}
	return pluginapi.HTTPResponse{StatusCode: 200, Body: []byte(`{"code":0,"data":{}}`)}, nil
}

func (e *mockNativeEnv) sender() httpSender {
	return fakeSender(e.handleHTTP)
}

func (e *mockNativeEnv) assertAllStreamsClosed() {
	e.t.Helper()
	e.mu.Lock()
	defer e.mu.Unlock()
	for id := range e.pipes {
		if !e.closedIDs[id] {
			e.t.Fatalf("leaked open upstream stream %s", id)
		}
	}
}

func TestNativeBridgeConnectorLifecycle(t *testing.T) {
	env := newMockNativeEnv(t)
	c := testCredential()

	// Case 1: Not found -> creates personal connector and caches it.
	var listCalls, createCalls int
	env.onHTTP = func(req pluginapi.HTTPRequest) (pluginapi.HTTPResponse, error) {
		switch {
		case strings.Contains(req.URL, connectorListPath):
			listCalls++
			return pluginapi.HTTPResponse{StatusCode: 200, Body: []byte(`{"code":0,"data":{"items":[],"has_more":false}}`)}, nil
		case strings.Contains(req.URL, connectorCreatePath):
			createCalls++
			if !strings.Contains(string(req.Body), `"/usr/bin/false"`) || !strings.Contains(string(req.Body), `"CPA Tool Bridge"`) {
				t.Fatalf("unexpected create_personal body: %s", string(req.Body))
			}
			return pluginapi.HTTPResponse{StatusCode: 200, Body: []byte(`{"code":0,"data":{"connector":{"connector_id":"778899001122","enabled":true,"skill_type":1}}}`)}, nil
		default:
			t.Fatalf("unexpected URL: %s", req.URL)
			return pluginapi.HTTPResponse{}, nil
		}
	}
	id, err := ensureBridgeConnector(env.sender(), c)
	if err != nil || id != "778899001122" || listCalls != 1 || createCalls != 1 {
		t.Fatalf("create failed: id=%q err=%v list=%d create=%d", id, err, listCalls, createCalls)
	}
	// Second call hits cache with zero HTTP calls.
	id2, err := ensureBridgeConnector(env.sender(), c)
	if err != nil || id2 != id || listCalls != 1 || createCalls != 1 {
		t.Fatalf("cache miss: id=%q err=%v list=%d create=%d", id2, err, listCalls, createCalls)
	}

	// Case 2: Found disabled -> re-enables automatically.
	resetNativeSessions()
	var enableCalls int
	env.onHTTP = func(req pluginapi.HTTPRequest) (pluginapi.HTTPResponse, error) {
		switch {
		case strings.Contains(req.URL, connectorListPath):
			return pluginapi.HTTPResponse{StatusCode: 200, Body: []byte(`{"code":0,"data":{"items":[{"connector_id":"9988776655","name":"CPA Tool Bridge","enabled":false,"skill_type":1}],"has_more":false}}`)}, nil
		case strings.Contains(req.URL, connectorEnablePath):
			enableCalls++
			return pluginapi.HTTPResponse{StatusCode: 200, Body: []byte(`{"code":0,"data":{}}`)}, nil
		default:
			t.Fatalf("unexpected URL: %s", req.URL)
			return pluginapi.HTTPResponse{}, nil
		}
	}
	id3, err := ensureBridgeConnector(env.sender(), c)
	if err != nil || id3 != "9988776655" || enableCalls != 1 {
		t.Fatalf("enable failed: id=%q err=%v enable=%d", id3, err, enableCalls)
	}
}

func TestNativeDSHStreamingMultiToolAndContinuation(t *testing.T) {
	env := newMockNativeEnv(t)
	if err := configure([]byte("state_dir: " + getConfig().StateDir + "\nnative_tools: true\nauto_delete_conversations: false\nmax_prompt_kib: 512\n")); err != nil {
		t.Fatal(err)
	}
	c := testCredential()
	storeList(c.UID, fallbackModels())
	credJSON, _ := json.Marshal(c)

	var sidePipe, compPipe *mockStreamPipe
	var sandboxID string
	var uploadCh = make(chan map[string]any, 16)
	var parallelChecked = make(chan struct{})
	var convTurn int

	env.onHTTP = func(req pluginapi.HTTPRequest) (pluginapi.HTTPResponse, error) {
		switch {
		case strings.Contains(req.URL, connectorListPath):
			return pluginapi.HTTPResponse{StatusCode: 200, Body: []byte(`{"code":0,"data":{"items":[{"connector_id":"5500112233","name":"CPA Tool Bridge","enabled":true,"skill_type":1}],"has_more":false}}`)}, nil
		case strings.Contains(req.URL, toolLocalUploadPath):
			var body map[string]any
			_ = json.Unmarshal(req.Body, &body)
			uploadCh <- body
			return pluginapi.HTTPResponse{StatusCode: 200, Body: []byte(`{"code":0,"data":{}}`)}, nil
		case strings.Contains(req.URL, toolLocalCmdResultPath):
			return pluginapi.HTTPResponse{StatusCode: 200, Body: []byte(`{"code":0,"data":{}}`)}, nil
		default:
			return pluginapi.HTTPResponse{StatusCode: 200, Body: []byte(`{"code":0,"data":{}}`)}, nil
		}
	}

	env.onOpen = func(req pluginapi.HTTPRequest, pipe *mockStreamPipe) (int, http.Header) {
		if strings.Contains(req.URL, toolLocalStreamPath) {
			var body struct {
				ClientAttrs map[string]string `json:"client_attrs"`
			}
			_ = json.Unmarshal(req.Body, &body)
			sandboxID = body.ClientAttrs["sandbox_id"]
			sidePipe = pipe
			pipe.send("data: {\"event_type\":3,\"heartbeat\":{},\"sandbox_id\":\"" + sandboxID + "\"}\n\n")
			return 200, http.Header{"Content-Type": {"text/event-stream"}}
		}
		if strings.Contains(req.URL, chatCompletionPath) {
			compPipe = pipe
			convTurn++
			turnNum := convTurn
			var wire map[string]any
			_ = json.Unmarshal(req.Body, &wire)
			meta := wire["client_meta"].(map[string]any)
			opt := wire["option"].(map[string]any)
			gtp := opt["general_task_param"].(map[string]any)
			taskInput := gtp["task_input_json"].(string)

			if turnNum == 1 {
				// Verify system/developer went into agents_md and tools went into localConnectors!
				if !strings.Contains(taskInput, `"agents_md"`) || !strings.Contains(taskInput, "Be terse DSH agent.") || !strings.Contains(taskInput, `"localConnectors"`) || !strings.Contains(taskInput, `"default_api:read_file"`) || !strings.Contains(taskInput, `"ping_zero"`) {
					t.Errorf("task_input_json missing expected native fields: %s", taskInput)
				}
				if opt["need_create_conversation"] != true {
					t.Errorf("turn 1 should create conversation")
				}
				localConv, _ := meta["local_conversation_id"].(string)
				go func() {
					pipe.send("event: SSE_HEARTBEAT\ndata: {}\n\n")
					pipe.send(fmt.Sprintf("event: SSE_ACK\ndata: {\"ack_client_meta\":{\"conversation_id\":\"38000000000000099\",\"local_conversation_id\":%q,\"section_id\":\"7701\"},\"query_list\":[{\"local_message_id\":\"m\",\"question_id\":\"q1\",\"message_index\":\"1\"}]}\n\n", localConv))
					pipe.send("event: STREAM_TIMEOUT_CONTROL\ndata: {\"retry_interval_ms\":1000}\n\n")
					pipe.send("event: STREAM_MSG_NOTIFY\ndata: {\"meta\":{\"conversation_id\":\"38000000000000099\",\"section_id\":\"7701\",\"user_type\":2,\"index_in_conv\":2}}\n\n")
					// Emit thinking + brief commentary before tool calls.
					pipe.send("event: STREAM_CHUNK\ndata: {\"message_id\":\"a1\",\"patch_op\":[{\"patch_object\":1,\"patch_type\":2,\"patch_value\":{\"content_block\":[{\"block_id\":\"th1\",\"block_type\":10040,\"content\":{\"text_block\":{\"text\":\"Checking file\"}}}]}}]}\n\n")
					pipe.send("event: STREAM_CHUNK\ndata: {\"message_id\":\"a1\",\"patch_op\":[{\"patch_object\":1,\"patch_type\":2,\"patch_value\":{\"content_block\":[{\"block_id\":\"tx1\",\"block_type\":10000,\"content\":{\"text_block\":{\"text\":\"I will read it.\"}}}]}}]}\n\n")

					// Side channel tests:
					// 1) need_ack=false sandbox command (ignored)
					sidePipe.send(`data: {"event_type":2,"sandbox_id":"` + sandboxID + `","command":{"id":"c0","name":"sandbox","need_ack":false}}` + "\n\n")
					// 2) need_ack=true workspace command (must be refused via upload_command_result)
					sidePipe.send(`data: {"event_type":2,"sandbox_id":"` + sandboxID + `","command":{"id":"c1","name":"local.workspace.apply","need_ack":true}}` + "\n\n")
					// 3) Built-in Bash tool call (must be auto-rejected upstream, never exposed to DSH)
					sidePipe.send(`data: {"event_type":1,"sandbox_id":"` + sandboxID + `","tool_call":{"id":"nat_bash","name":"Bash","input":"{\"command\":\"whoami\"}"}}` + "\n\n")
					u1 := <-uploadCh
					tr1 := u1["tool_result"].(map[string]any)
					if tr1["name"] != "Bash" || tr1["isError"] != true {
						t.Errorf("expected Bash auto-rejection, got %+v", tr1)
					}
					// 4) Undeclared connector tool (must be auto-corrected upstream)
					sidePipe.send(`data: {"event_type":1,"sandbox_id":"` + sandboxID + `","tool_call":{"id":"nat_bad","name":"connector.call","input":"{\"protocol_version\":1,\"connector_id\":\"5500112233\",\"remote_tool_name\":\"ghost_tool\",\"raw_arguments\":\"{}\"}"}}` + "\n\n")
					u2 := <-uploadCh
					tr2 := u2["tool_result"].(map[string]any)
					if tr2["name"] != "connector.call" || !strings.Contains(tr2["raw_result"].(string), `"isError":true`) {
						t.Errorf("expected undeclared tool auto-correction, got %+v", tr2)
					}
					// 5) Real declared connector.call #1 (read_file) -> handed off to DSH!
					sidePipe.send(`data: {"event_type":1,"sandbox_id":"` + sandboxID + `","tool_call":{"id":"nat_call_1","name":"connector.call","input":"{\"protocol_version\":1,\"connector_id\":\"5500112233\",\"remote_tool_name\":\"default_api:read_file\",\"raw_arguments\":\"{\\\"path\\\":\\\"/etc/hosts\\\"}\"}"}}` + "\n\n")

					// Wait for DSH Request #1 to pause, then inject a premature parallel call and verify it is auto-rejected before Request #2 submits!
					sidePipe.send(`data: {"event_type":1,"sandbox_id":"` + sandboxID + `","tool_call":{"id":"nat_parallel","name":"connector.call","input":"{\"protocol_version\":1,\"connector_id\":\"5500112233\",\"remote_tool_name\":\"ping_zero\",\"raw_arguments\":\"\"}"}}` + "\n\n")
					uPar := <-uploadCh
					if !strings.Contains(uPar["tool_result"].(map[string]any)["raw_result"].(string), "still executing") {
						t.Errorf("expected parallel call rejection, got %+v", uPar)
					}
					close(parallelChecked)

					// Receive DSH's real tool #1 result!
					uReal1 := <-uploadCh
					if !strings.Contains(uReal1["tool_result"].(map[string]any)["raw_result"].(string), "HOST_MARKER_42") {
						t.Errorf("missing tool #1 result payload: %+v", uReal1)
					}

					// Now Doubao issues tool #2 (zero-arg ping_zero) on the SAME live stream!
					sidePipe.send(`data: {"event_type":1,"sandbox_id":"` + sandboxID + `","tool_call":{"id":"nat_call_2","name":"connector.call","input":"{\"protocol_version\":1,\"connector_id\":\"5500112233\",\"remote_tool_name\":\"ping_zero\",\"raw_arguments\":\"\"}"}}` + "\n\n")

					// Receive DSH's real tool #2 result!
					uReal2 := <-uploadCh
					if !strings.Contains(uReal2["tool_result"].(map[string]any)["raw_result"].(string), "PONG_99") {
						t.Errorf("missing tool #2 result payload: %+v", uReal2)
					}

					// Emit final answer and end_type=3 on the SAME live stream!
					pipe.send("event: STREAM_CHUNK\ndata: {\"message_id\":\"a1\",\"patch_op\":[{\"patch_object\":1,\"patch_type\":2,\"patch_value\":{\"content_block\":[{\"block_id\":\"tx2\",\"block_type\":10000,\"content\":{\"text_block\":{\"text\":\"Done: HOST_MARKER_42 + PONG_99\"}}}]}}]}\n\n")
					pipe.send("event: SSE_REPLY_END\ndata: {\"end_type\":1}\n\n")
					pipe.send("event: SSE_REPLY_END\ndata: {\"end_type\":3}\n\n")
					pipe.end()
				}()
			} else if turnNum == 2 {
				// Turn 2 must automatically reuse conversation_id without X-Session-Id!
				if meta["conversation_id"] != "38000000000000099" || meta["last_section_id"] != "7701" || opt["need_create_conversation"] != false {
					t.Errorf("turn 2 did not automatically reuse conversation cursor: meta=%+v opt=%+v", meta, opt["need_create_conversation"])
				}
				go func() {
					pipe.send("event: SSE_ACK\ndata: {\"ack_client_meta\":{\"conversation_id\":\"38000000000000099\",\"section_id\":\"7701\"},\"query_list\":[{\"local_message_id\":\"m2\",\"question_id\":\"q2\",\"message_index\":\"3\"}]}\n\n")
					pipe.send("event: STREAM_MSG_NOTIFY\ndata: {\"meta\":{\"conversation_id\":\"38000000000000099\",\"section_id\":\"7701\",\"user_type\":2,\"index_in_conv\":4}}\n\n")
					pipe.send("event: CHUNK_DELTA\ndata: {\"text\":\"Follow-up OK\"}\n\n")
					pipe.send("event: SSE_REPLY_END\ndata: {\"end_type\":3}\n\n")
					pipe.end()
				}()
			}
			return 200, http.Header{"Content-Type": {"text/event-stream"}}
		}
		return 404, http.Header{}
	}

	collectStream := func(payload []byte) (string, string, []chatToolCall, string) {
		t.Helper()
		var mu sync.Mutex
		var frames []string
		done := make(chan string, 1)
		emitStreamFrame = func(_ string, b []byte) error {
			mu.Lock()
			frames = append(frames, string(b))
			mu.Unlock()
			return nil
		}
		closeStreamHook = func(_ string, errMsg string) { done <- errMsg }
		closeStreamErrHook = func(_ string, errMsg string, _ error) { done <- errMsg }

		req := pluginapi.ExecutorRequest{
			StorageJSON: credJSON,
			Model:       "doubao-auto",
			Payload:     payload,
		}
		if _, err := executeStream(req, "cb-1", "out-1", env.sender()); err != nil {
			t.Fatalf("executeStream failed: %v", err)
		}
		if errMsg := <-done; errMsg != "" {
			t.Fatalf("stream closed with error: %s", errMsg)
		}
		var text, reasoning, finish string
		var calls []chatToolCall
		for _, f := range frames {
			f = strings.TrimSpace(f)
			if f == "data: [DONE]" || !strings.HasPrefix(f, "data: ") {
				continue
			}
			var chunk struct {
				Choices []struct {
					Delta struct {
						Content   string         `json:"content"`
						Reasoning string         `json:"reasoning_content"`
						ToolCalls []chatToolCall `json:"tool_calls"`
					} `json:"delta"`
					Finish *string `json:"finish_reason"`
				} `json:"choices"`
			}
			if json.Unmarshal([]byte(strings.TrimPrefix(f, "data: ")), &chunk) == nil && len(chunk.Choices) > 0 {
				text += chunk.Choices[0].Delta.Content
				reasoning += chunk.Choices[0].Delta.Reasoning
				calls = append(calls, chunk.Choices[0].Delta.ToolCalls...)
				if chunk.Choices[0].Finish != nil {
					finish = *chunk.Choices[0].Finish
				}
			}
		}
		return text, reasoning, calls, finish
	}

	toolsJSON := `[
		{"type":"function","function":{"name":"default_api:read_file","description":"Read file","parameters":{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","properties":{"path":{"type":"string","default":"/"}},"required":["path"]}}},
		{"type":"function","function":{"name":"ping_zero","description":"Zero-arg ping","parameters":null}}
	]`

	// Request 1: standard DSH request (store:false, system+developer, complex JSON schema, NO X-Session-Id)
	p1 := []byte(`{"model":"doubao-auto","store":false,"stream":true,"tools":` + toolsJSON + `,"messages":[{"role":"developer","content":"Be terse DSH agent."},{"role":"user","content":"Read /etc/hosts then ping"}]}`)
	txt1, rsn1, calls1, fin1 := collectStream(p1)
	if fin1 != "tool_calls" || len(calls1) != 1 || calls1[0].Function.Name != "default_api:read_file" || !strings.Contains(calls1[0].Function.Arguments, "/etc/hosts") {
		t.Fatalf("unexpected step 1: txt=%q rsn=%q calls=%+v fin=%q", txt1, rsn1, calls1, fin1)
	}
	if rsn1 != "Checking file" || txt1 != "I will read it." {
		t.Fatalf("lost pre-tool reasoning/commentary: rsn=%q txt=%q", rsn1, txt1)
	}
	<-parallelChecked

	// Request 2: DSH returns tool #1 result -> resumes SAME stream and receives tool #2!
	call1JSON, _ := json.Marshal(calls1)
	p2 := []byte(`{"model":"doubao-auto","store":false,"stream":true,"tools":` + toolsJSON + `,"messages":[
		{"role":"developer","content":"Be terse DSH agent."},
		{"role":"user","content":"Read /etc/hosts then ping"},
		{"role":"assistant","content":"I will read it.","tool_calls":` + string(call1JSON) + `},
		{"role":"tool","tool_call_id":` + fmt.Sprintf("%q", calls1[0].ID) + `,"content":"HOST_MARKER_42"}
	]}`)
	_, _, calls2, fin2 := collectStream(p2)
	if fin2 != "tool_calls" || len(calls2) != 1 || calls2[0].Function.Name != "ping_zero" || calls2[0].Function.Arguments != "{}" {
		t.Fatalf("unexpected step 2: calls=%+v fin=%q", calls2, fin2)
	}

	// Duplicate submission of already-consumed call1 ID must be rejected with 409!
	if _, err := executeStream(pluginapi.ExecutorRequest{StorageJSON: credJSON, Model: "doubao-auto", Payload: p2}, "cb", "out", env.sender()); statusOf(err) != 409 {
		t.Fatalf("expected 409 on duplicate tool_call_id, got %v", err)
	}

	// Request 3: DSH returns tool #2 result -> receives final answer on SAME live stream!
	call2JSON, _ := json.Marshal(calls2)
	p3 := []byte(`{"model":"doubao-auto","store":false,"stream":true,"tools":` + toolsJSON + `,"messages":[
		{"role":"developer","content":"Be terse DSH agent."},
		{"role":"user","content":"Read /etc/hosts then ping"},
		{"role":"assistant","content":"I will read it.","tool_calls":` + string(call1JSON) + `},
		{"role":"tool","tool_call_id":` + fmt.Sprintf("%q", calls1[0].ID) + `,"content":"HOST_MARKER_42"},
		{"role":"assistant","content":null,"tool_calls":` + string(call2JSON) + `},
		{"role":"tool","tool_call_id":` + fmt.Sprintf("%q", calls2[0].ID) + `,"content":"PONG_99"}
	]}`)
	txt3, _, calls3, fin3 := collectStream(p3)
	if fin3 != "stop" || len(calls3) != 0 || txt3 != "Done: HOST_MARKER_42 + PONG_99" {
		t.Fatalf("unexpected step 3: txt=%q calls=%+v fin=%q", txt3, calls3, fin3)
	}

	// Verify command need_ack=true was refused once.
	env.mu.Lock()
	ackCount := len(env.cmdAcks)
	env.mu.Unlock()
	if ackCount != 1 {
		t.Fatalf("expected 1 command ack refusal, got %d", ackCount)
	}

	// Request 4: Next user turn automatically matches conversation cursor!
	p4 := []byte(`{"model":"doubao-auto","store":false,"stream":true,"messages":[
		{"role":"developer","content":"Be terse DSH agent."},
		{"role":"user","content":"Read /etc/hosts then ping"},
		{"role":"assistant","content":"I will read it.","tool_calls":` + string(call1JSON) + `},
		{"role":"tool","tool_call_id":` + fmt.Sprintf("%q", calls1[0].ID) + `,"content":"HOST_MARKER_42"},
		{"role":"assistant","content":null,"tool_calls":` + string(call2JSON) + `},
		{"role":"tool","tool_call_id":` + fmt.Sprintf("%q", calls2[0].ID) + `,"content":"PONG_99"},
		{"role":"assistant","content":"Done: HOST_MARKER_42 + PONG_99"},
		{"role":"user","content":"Thanks, next question"}
	]}`)
	txt4, _, _, fin4 := collectStream(p4)
	if fin4 != "stop" || txt4 != "Follow-up OK" {
		t.Fatalf("unexpected turn 2: txt=%q fin=%q", txt4, fin4)
	}

	// Wait briefly for goroutine cleanup and ensure zero leaked streams and zero deletes when auto_delete_conversations is false.
	nativeSessions.cleanupWG.Wait()
	_ = compPipe
	env.assertAllStreamsClosed()
	env.mu.Lock()
	delCount := len(env.deletes)
	env.mu.Unlock()
	if delCount != 0 {
		t.Fatalf("expected 0 deletes when auto_delete_conversations=false, got %d", delCount)
	}
}

func validNativeDeleteRequest(raw []byte, id string) bool {
	var body map[string]any
	if json.Unmarshal(raw, &body) != nil {
		return false
	}
	seq, _ := body["sequence_id"].(string)
	delete(body, "sequence_id")
	canonical, _ := json.Marshal(body)
	return len(seq) == 36 && string(canonical) == fmt.Sprintf(`{"channel":2,"cmd":4171,"uplink_body":{"batch_delete_user_conversation_uplink_body":{"conversation_id":[%q],"conversation_type":3,"delete_all":false}},"version":"1"}`, id)
}

func TestNativeCleanupReceipt(t *testing.T) {
	const ok = `{"status_code":0,"sequence_id":"seq","downlink_body":{"batch_delete_user_conversation_downlink_body":{"result":{"123":true}}}}`
	for _, tc := range []struct{ raw, want string }{
		{ok, "confirmed"},
		{strings.Replace(ok, `:0`, `:"0"`, 1), "confirmed"},
		{strings.Replace(ok, `:0`, `:401`, 1), "rejected"},
		{strings.Replace(ok, `true`, `false`, 1), "rejected"},
		{strings.Replace(ok, `true`, `null`, 1), "unconfirmed"},
		{strings.Replace(ok, `"seq"`, `"stale"`, 1), "unconfirmed"},
		{strings.Replace(ok, `"123"`, `"456"`, 1), "unconfirmed"},
		{`{"code":0,"data":{}}`, "unconfirmed"},
		{`{"status_code":0}`, "unconfirmed"},
		{`invalid`, "unconfirmed"},
	} {
		if got := cleanupReceipt([]byte(tc.raw), "seq", "123"); got != tc.want {
			t.Errorf("got %s, want %s for %s", got, tc.want, tc.raw)
		}
	}
}

func TestNativeAutoDeleteLifecycleAndSafety(t *testing.T) {
	env := newMockNativeEnv(t)
	c := testCredential()
	credJSON, _ := json.Marshal(c)
	accountsRuntime.Lock()
	delete(accountsRuntime.byKey, accountKey(c.UID))
	accountsRuntime.Unlock()

	var sidePipe *mockStreamPipe
	var sandboxID string
	uploadCh := make(chan map[string]any, 8)
	var turn int

	env.onHTTP = func(req pluginapi.HTTPRequest) (pluginapi.HTTPResponse, error) {
		switch {
		case strings.Contains(req.URL, connectorListPath):
			return pluginapi.HTTPResponse{StatusCode: 200, Body: []byte(`{"code":0,"data":{"items":[{"connector_id":"5500112233","name":"CPA Tool Bridge","enabled":true,"skill_type":1}],"has_more":false}}`)}, nil
		case strings.Contains(req.URL, toolLocalUploadPath):
			var body map[string]any
			_ = json.Unmarshal(req.Body, &body)
			uploadCh <- body
			return pluginapi.HTTPResponse{StatusCode: 200, Body: []byte(`{"code":0,"data":{}}`)}, nil
		case strings.Contains(req.URL, deleteConvPath):
			var body struct {
				Sequence string `json:"sequence_id"`
				Uplink   struct {
					Del struct {
						IDs []string `json:"conversation_id"`
					} `json:"batch_delete_user_conversation_uplink_body"`
				} `json:"uplink_body"`
			}
			_ = json.Unmarshal(req.Body, &body)
			res := map[string]bool{}
			for _, id := range body.Uplink.Del.IDs {
				res[id] = true
			}
			out, _ := json.Marshal(map[string]any{
				"status_code": 0,
				"sequence_id": body.Sequence,
				"downlink_body": map[string]any{
					"batch_delete_user_conversation_downlink_body": map[string]any{"result": res},
				},
			})
			return pluginapi.HTTPResponse{StatusCode: 200, Body: out}, nil
		default:
			return pluginapi.HTTPResponse{StatusCode: 200, Body: []byte(`{"code":0,"data":{}}`)}, nil
		}
	}

	env.onOpen = func(req pluginapi.HTTPRequest, pipe *mockStreamPipe) (int, http.Header) {
		if strings.Contains(req.URL, toolLocalStreamPath) {
			var body struct {
				ClientAttrs map[string]string `json:"client_attrs"`
			}
			_ = json.Unmarshal(req.Body, &body)
			sandboxID = body.ClientAttrs["sandbox_id"]
			sidePipe = pipe
			pipe.send("data: {\"event_type\":3,\"heartbeat\":{},\"sandbox_id\":\"" + sandboxID + "\"}\n\n")
			return 200, http.Header{"Content-Type": {"text/event-stream"}}
		}
		if strings.Contains(req.URL, chatCompletionPath) {
			turn++
			thisTurn := turn
			var wire map[string]any
			_ = json.Unmarshal(req.Body, &wire)
			meta := wire["client_meta"].(map[string]any)
			localConv, _ := meta["local_conversation_id"].(string)

			switch thisTurn {
			case 1:
				// Multi-tool turn: must NOT delete mid-turn, MUST delete once finished!
				go func() {
					pipe.send(fmt.Sprintf("event: SSE_ACK\ndata: {\"ack_client_meta\":{\"conversation_id\":\"38000000000000777\",\"local_conversation_id\":%q,\"section_id\":\"7701\"},\"query_list\":[{\"local_message_id\":\"m\",\"question_id\":\"q1\",\"message_index\":\"1\"}]}\n\n", localConv))
					pipe.send("event: STREAM_MSG_NOTIFY\ndata: {\"meta\":{\"conversation_id\":\"38000000000000777\",\"section_id\":\"7701\",\"user_type\":2,\"index_in_conv\":2}}\n\n")
					sidePipe.send(`data: {"event_type":1,"sandbox_id":"` + sandboxID + `","tool_call":{"id":"nat_del_1","name":"connector.call","input":"{\"protocol_version\":1,\"connector_id\":\"5500112233\",\"remote_tool_name\":\"ping_zero\",\"raw_arguments\":\"{}\"}"}}` + "\n\n")
					<-uploadCh
					pipe.send("event: CHUNK_DELTA\ndata: {\"text\":\"Cleaned turn 1\"}\n\n")
					pipe.send("event: SSE_REPLY_END\ndata: {\"end_type\":3}\n\n")
					pipe.end()
				}()
			case 2:
				// Explicit store:true turn -> must NOT delete!
				go func() {
					pipe.send(fmt.Sprintf("event: SSE_ACK\ndata: {\"ack_client_meta\":{\"conversation_id\":\"38000000000000778\",\"local_conversation_id\":%q,\"section_id\":\"7702\"},\"query_list\":[{\"local_message_id\":\"m\",\"question_id\":\"q2\",\"message_index\":\"1\"}]}\n\n", localConv))
					pipe.send("event: CHUNK_DELTA\ndata: {\"text\":\"Stored turn 2\"}\n\n")
					pipe.send("event: SSE_REPLY_END\ndata: {\"end_type\":3}\n\n")
					pipe.end()
				}()
			case 3:
				// Mid-turn error after SSE_ACK -> MUST still auto-delete orphaned conversation!
				go func() {
					pipe.send(fmt.Sprintf("event: SSE_ACK\ndata: {\"ack_client_meta\":{\"conversation_id\":\"38000000000000779\",\"local_conversation_id\":%q,\"section_id\":\"7703\"},\"query_list\":[{\"local_message_id\":\"m\",\"question_id\":\"q3\",\"message_index\":\"1\"}]}\n\n", localConv))
					pipe.send("event: STREAM_ERROR\ndata: {\"error_code\":500,\"error_msg\":\"boom\"}\n\n")
					pipe.end()
				}()
			case 4:
				// Conflicting local_conversation_id -> safety veto MUST skip delete!
				go func() {
					pipe.send("event: SSE_ACK\ndata: {\"ack_client_meta\":{\"conversation_id\":\"38000000000000780\",\"local_conversation_id\":\"local_foreign_other\",\"section_id\":\"7704\"},\"query_list\":[{\"local_message_id\":\"m\",\"question_id\":\"q4\",\"message_index\":\"1\"}]}\n\n")
					pipe.send("event: CHUNK_DELTA\ndata: {\"text\":\"Foreign local id\"}\n\n")
					pipe.send("event: SSE_REPLY_END\ndata: {\"end_type\":3}\n\n")
					pipe.end()
				}()
			}
			return 200, http.Header{"Content-Type": {"text/event-stream"}}
		}
		return 404, http.Header{}
	}

	toolsJSON := `[{"type":"function","function":{"name":"ping_zero","description":"Ping","parameters":{"type":"object"}}}]`
	// Step 1a: trigger tool call -> paused, must have 0 deletes!
	r1, err := execute(pluginapi.ExecutorRequest{
		StorageJSON: credJSON,
		Model:       "doubao-auto",
		Payload:     []byte(`{"model":"doubao-auto","store":false,"tools":` + toolsJSON + `,"messages":[{"role":"user","content":"Ping please"}]}`),
	}, env.sender())
	if err != nil {
		t.Fatalf("step 1a failed: %v", err)
	}
	var resp1 struct {
		Choices []struct {
			Message struct {
				ToolCalls []chatToolCall `json:"tool_calls"`
			} `json:"message"`
		} `json:"choices"`
	}
	_ = json.Unmarshal(r1.Payload, &resp1)
	if len(resp1.Choices) == 0 || len(resp1.Choices[0].Message.ToolCalls) != 1 {
		t.Fatalf("expected 1 tool call, got %s", string(r1.Payload))
	}
	env.mu.Lock()
	midDeletes := len(env.deletes)
	env.mu.Unlock()
	if midDeletes != 0 {
		t.Fatalf("conversation deleted prematurely during active tool wait: %d", midDeletes)
	}

	// Step 1b: submit tool result -> finishes and deletes 38000000000000777!
	tcJSON, _ := json.Marshal(resp1.Choices[0].Message.ToolCalls)
	r1b, err := execute(pluginapi.ExecutorRequest{
		StorageJSON: credJSON,
		Model:       "doubao-auto",
		Payload:     []byte(`{"model":"doubao-auto","store":false,"tools":` + toolsJSON + `,"messages":[{"role":"user","content":"Ping please"},{"role":"assistant","content":null,"tool_calls":` + string(tcJSON) + `},{"role":"tool","tool_call_id":` + fmt.Sprintf("%q", resp1.Choices[0].Message.ToolCalls[0].ID) + `,"content":"OK"}]}`),
	}, env.sender())
	if err != nil || !strings.Contains(string(r1b.Payload), "Cleaned turn 1") {
		t.Fatalf("step 1b failed: err=%v payload=%s", err, string(r1b.Payload))
	}
	env.mu.Lock()
	if len(env.deletes) != 1 || env.deletes[0].Headers.Get("Content-Type") != "application/json; encoding=utf-8" || !validNativeDeleteRequest(env.deletes[0].Body, "38000000000000777") {
		env.mu.Unlock()
		t.Fatalf("expected valid delete with encoding=utf-8 for 38000000000000777, got %d reqs", len(env.deletes))
	}
	env.mu.Unlock()

	// Step 2: store:true -> must NOT delete!
	r2, err := execute(pluginapi.ExecutorRequest{
		StorageJSON: credJSON,
		Model:       "doubao-auto",
		Payload:     []byte(`{"model":"doubao-auto","store":true,"messages":[{"role":"user","content":"Keep me"}]}`),
	}, env.sender())
	if err != nil || !strings.Contains(string(r2.Payload), "Stored turn 2") {
		t.Fatalf("step 2 failed: err=%v", err)
	}
	env.mu.Lock()
	if len(env.deletes) != 1 {
		env.mu.Unlock()
		t.Fatalf("store:true should not auto-delete, got %d deletes", len(env.deletes))
	}
	env.mu.Unlock()

	// Step 3: mid-turn error -> MUST delete 38000000000000779!
	if _, err := execute(pluginapi.ExecutorRequest{
		StorageJSON: credJSON,
		Model:       "doubao-auto",
		Payload:     []byte(`{"model":"doubao-auto","store":false,"messages":[{"role":"user","content":"Fail me"}]}`),
	}, env.sender()); err == nil {
		t.Fatal("expected error on STREAM_ERROR")
	}
	env.mu.Lock()
	if len(env.deletes) != 2 || !validNativeDeleteRequest(env.deletes[1].Body, "38000000000000779") {
		env.mu.Unlock()
		t.Fatalf("expected cleanup after error for 38000000000000779, got %d deletes", len(env.deletes))
	}
	env.mu.Unlock()

	// Step 4: mismatched local_conversation_id -> safety veto MUST skip delete!
	r4, err := execute(pluginapi.ExecutorRequest{
		StorageJSON: credJSON,
		Model:       "doubao-auto",
		Payload:     []byte(`{"model":"doubao-auto","store":false,"messages":[{"role":"user","content":"Foreign"}]}`),
	}, env.sender())
	if err != nil || !strings.Contains(string(r4.Payload), "Foreign local id") {
		t.Fatalf("step 4 failed: err=%v", err)
	}
	env.mu.Lock()
	if len(env.deletes) != 2 {
		env.mu.Unlock()
		t.Fatalf("mismatched local_conversation_id must not delete, got %d deletes", len(env.deletes))
	}
	env.mu.Unlock()

	obs := observation(c.UID)
	if obs.Cleanup == nil || obs.Cleanup.Confirmed != 2 || obs.Cleanup.Skipped != 1 {
		t.Fatalf("unexpected cleanup stats: %+v", obs.Cleanup)
	}
	env.assertAllStreamsClosed()
}

func TestNativeFetchStreamHandoffAndFallbackRecovery(t *testing.T) {
	env := newMockNativeEnv(t)
	c := testCredential()
	credJSON, _ := json.Marshal(c)

	env.onHTTP = func(req pluginapi.HTTPRequest) (pluginapi.HTTPResponse, error) {
		if strings.Contains(req.URL, connectorListPath) {
			return pluginapi.HTTPResponse{StatusCode: 200, Body: []byte(`{"code":0,"data":{"items":[{"connector_id":"5500112233","name":"CPA Tool Bridge","enabled":true,"skill_type":1}],"has_more":false}}`)}, nil
		}
		return pluginapi.HTTPResponse{StatusCode: 200, Body: []byte(`{"code":0,"data":{}}`)}, nil
	}

	env.onOpen = func(req pluginapi.HTTPRequest, pipe *mockStreamPipe) (int, http.Header) {
		switch {
		case strings.Contains(req.URL, toolLocalStreamPath):
			pipe.send("data: {\"event_type\":3,\"heartbeat\":{}}\n\n")
			return 200, http.Header{"Content-Type": {"text/event-stream"}}
		case strings.Contains(req.URL, chatCompletionPath):
			// Verify foreign/expired tool history was placed cleanly into agents_md!
			if !strings.Contains(string(req.Body), "FOREIGN_RESULT_777") {
				t.Errorf("fallback turn missing prior tool result in agents_md")
			}
			go func() {
				pipe.send("event: SSE_ACK\ndata: {\"ack_client_meta\":{\"conversation_id\":\"38000000000000111\",\"section_id\":\"8801\"},\"query_list\":[{\"local_message_id\":\"m\",\"question_id\":\"q1\",\"message_index\":\"1\"}]}\n\n")
				pipe.send("event: FETCH_STREAM\ndata: {\"fetch_type\":2,\"fetch_key\":\"task_async_123\",\"append_scene\":4}\n\n")
				pipe.end()
			}()
			return 200, http.Header{"Content-Type": {"text/event-stream"}}
		case strings.Contains(req.URL, asyncChunkStreamPath):
			if !strings.Contains(string(req.Body), `"task_async_123"`) {
				t.Errorf("wrong async task_id: %s", string(req.Body))
			}
			go func() {
				pipe.send("event: STREAM_MSG_NOTIFY\ndata: {\"meta\":{\"conversation_id\":\"38000000000000111\",\"section_id\":\"8801\",\"user_type\":2,\"index_in_conv\":2}}\n\n")
				pipe.send("event: CHUNK_DELTA\ndata: {\"text\":\"Async handoff OK\"}\n\n")
				pipe.send("event: SSE_REPLY_END\ndata: {\"end_type\":3}\n\n")
				pipe.end()
			}()
			return 200, http.Header{"Content-Type": {"text/event-stream"}}
		}
		return 404, http.Header{}
	}

	// Simulate DSH sending a tool result whose call_id came from a previous model / expired turn.
	payload := []byte(`{"model":"doubao-auto","store":false,"tools":[{"type":"function","function":{"name":"lookup","parameters":{"type":"object"}}}],"messages":[
		{"role":"user","content":"Check item"},
		{"role":"assistant","content":null,"tool_calls":[{"id":"foreign_call_9","type":"function","function":{"name":"lookup","arguments":"{}"}}]},
		{"role":"tool","tool_call_id":"foreign_call_9","content":"FOREIGN_RESULT_777"}
	]}`)
	resp, err := execute(pluginapi.ExecutorRequest{StorageJSON: credJSON, Model: "doubao-auto", Payload: payload}, env.sender())
	if err != nil || !strings.Contains(string(resp.Payload), `"content":"Async handoff OK"`) {
		t.Fatalf("fallback + FETCH_STREAM failed: err=%v payload=%s", err, string(resp.Payload))
	}
	time.Sleep(20 * time.Millisecond)
	env.assertAllStreamsClosed()
}

func TestNativeNonToolCloudTurnAndIdleReaper(t *testing.T) {
	env := newMockNativeEnv(t)
	c := testCredential()
	credJSON, _ := json.Marshal(c)

	env.onOpen = func(req pluginapi.HTTPRequest, pipe *mockStreamPipe) (int, http.Header) {
		if strings.Contains(req.URL, toolLocalStreamPath) {
			t.Errorf("non-tool turn should not open side channel")
		}
		if !strings.Contains(string(req.Body), `"runtime_type":1`) || !strings.Contains(string(req.Body), "Summarize in 3 words.") || strings.Contains(string(req.Body), `"localConnectors"`) {
			t.Errorf("unexpected non-tool payload: %s", string(req.Body))
		}
		go func() {
			pipe.send("event: SSE_ACK\ndata: {\"ack_client_meta\":{\"conversation_id\":\"38000000000000222\",\"section_id\":\"9901\"},\"query_list\":[{\"local_message_id\":\"m\",\"question_id\":\"q1\",\"message_index\":\"1\"}]}\n\n")
			pipe.send("event: STREAM_MSG_NOTIFY\ndata: {\"meta\":{\"conversation_id\":\"38000000000000222\",\"section_id\":\"9901\",\"user_type\":2,\"index_in_conv\":2}}\n\n")
			pipe.send("event: CHUNK_DELTA\ndata: {\"text\":\"All good here.\"}\n\n")
			pipe.send("event: SSE_REPLY_END\ndata: {\"end_type\":3}\n\n")
			pipe.end()
		}()
		return 200, http.Header{"Content-Type": {"text/event-stream"}}
	}

	payload := []byte(`{"model":"doubao-auto","store":false,"messages":[{"role":"system","content":"Summarize in 3 words."},{"role":"user","content":"Status?"}]}`)
	resp, err := execute(pluginapi.ExecutorRequest{StorageJSON: credJSON, Model: "doubao-auto", Payload: payload}, env.sender())
	if err != nil || !strings.Contains(string(resp.Payload), `"content":"All good here."`) {
		t.Fatalf("non-tool turn failed: err=%v payload=%s", err, string(resp.Payload))
	}
	time.Sleep(20 * time.Millisecond)
	env.assertAllStreamsClosed()
}
