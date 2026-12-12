package main

import (
	"encoding/json"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	"strings"
	"testing"
)

const weatherTool = `{"type":"function","function":{"name":"temperature","parameters":{"type":"object","required":["place"]}}}`
const goodCall = `<doubao_tool_call>{"name":"temperature","arguments":{"place":"A"}}</doubao_tool_call>`

func TestToolSplitAndRoundtrip(t *testing.T) {
	chat, e := parseChatRequest([]byte(`{"messages":[{"role":"user","content":"compare"}],"tools":[` + weatherTool + `],"tool_choice":"required"}`))
	if e != nil {
		t.Fatal(e)
	}
	batch := goodCall + "\n" + goodCall
	for i := 0; i <= len(batch); i++ {
		w := newStreamAnswer("demo", chat)
		for _, x := range []string{batch[:i], batch[i:]} {
			if len(w.frames(doubaoEvent{Content: x})) > 0 {
				t.Fatal("streamed unvalidated call")
			}
		}
		frames, err := w.finishFrames()
		if err != nil || len(frames) != 3 || strings.Count(string(frames[0]), `"name":"temperature"`) != 2 || !strings.Contains(string(frames[1]), `"finish_reason":"tool_calls"`) {
			t.Fatalf("split %d failed", i)
		}
	}
	reply, err := decodeReply(batch, chat)
	if err != nil || len(reply.ToolCalls) != 2 || reply.ToolCalls[0].ID == reply.ToolCalls[1].ID {
		t.Fatal("call pairing")
	}
	history := []normalizedMessage{{Role: "assistant", ToolCalls: reply.ToolCalls}, {Role: "tool", ToolCallID: reply.ToolCalls[1].ID, Content: "15"}, {Role: "tool", ToolCallID: reply.ToolCalls[0].ID, Content: "22"}}
	if err := validateTurns(history, nil, "auto", "", false); err != nil {
		t.Fatal(err)
	}
	if validateTurns(history[:2], nil, "auto", "", false) == nil {
		t.Fatal("accepted partial tool results")
	}
	history[2] = history[1]
	if validateTurns(history, nil, "auto", "", false) == nil {
		t.Fatal("accepted duplicate tool result")
	}
	for _, bad := range []string{goodCall[:len(goodCall)-1], goodCall + "text", strings.ReplaceAll(goodCall, "temperature", "unknown"), strings.ReplaceAll(goodCall, "place", "x"), `{"tool_calls":[{"name":"temperature","arguments":"short"}]}`, `{"tool_calls":[{"name":"temperature","arguments":null}]}`} {
		if _, e := decodeReply(bad, chat); e == nil {
			t.Fatal("accepted invalid call")
		}
	}
	chat.ParallelToolCalls = false
	if _, e := decodeReply(batch, chat); e == nil {
		t.Fatal("clipped calls instead of rejecting")
	}
}
func TestStrictStreamEndAndRedaction(t *testing.T) {
	clearModelCache()
	t.Cleanup(clearModelCache)
	c := testCredential()
	storeList(c.UID, fallbackModels())
	cred, _ := json.Marshal(c)
	const delta = "event: CHUNK_DELTA\ndata: {\"text\":\"result\"}\n\n"
	const done = "event: SSE_REPLY_END\ndata: {\"end_type\":1,\"msg_finish_attr\":{\"brief\":\"result\"}}\n\n"
	for _, v := range []struct {
		s  string
		ok bool
	}{{delta, false}, {delta + done, true}, {done, true}, {delta + "event: CHUNK_DELTA\ndata: {\n\n" + done, false}} {
		n := 0
		resp, err := execute(pluginapi.ExecutorRequest{Model: "doubao-auto", StorageJSON: cred, Payload: []byte(`{"messages":[{"role":"user","content":"test"}]}`)}, fakeSender(func(req pluginapi.HTTPRequest) (pluginapi.HTTPResponse, error) {
			n++
			return pluginapi.HTTPResponse{StatusCode: 200, Body: []byte(v.s)}, nil
		}))
		if (err == nil) != v.ok || n != 1 {
			t.Fatalf("ok %t, got %v requests %d", v.ok, err, n)
		}
		if v.ok && strings.Count(string(resp.Payload), "result") != 1 {
			t.Fatal("duplicated reply")
		}
	}
	if strings.Contains(classifyUpstream(401, nil, []byte(`{"message":"sensitive"}`)).Message, "sensitive") {
		t.Fatal("upstream leak")
	}
}
func TestUntrustedImagesNotSent(t *testing.T) {
	for _, src := range []string{"file:///private", "http://127.0.0.1/a", "https://localhost/a", "https://10.0.0.1/a", "data:image/png;base64,bm90LXBuZw=="} {
		_, err := prepareImages([]byte(`{"messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"`+src+`"}}]}]}`), testCredential(), fakeSender(func(pluginapi.HTTPRequest) (pluginapi.HTTPResponse, error) {
			t.Fatal("attempted upload")
			return pluginapi.HTTPResponse{}, nil
		}))
		if err == nil {
			t.Fatal("unsafe image accepted")
		}
	}
}
func TestLegacyMetadataRoundTrip(t *testing.T) {
	c := testCredential()
	raw, _ := json.Marshal(c)
	var meta map[string]any
	_ = json.Unmarshal(raw, &meta)
	meta["disabled"] = true
	meta["unknown"] = map[string]any{"color": "blue"}
	raw, _ = json.Marshal(meta)
	v := buildRefreshResponse(pluginapi.AuthRefreshRequest{AuthID: "old.json", StorageJSON: raw}, c)
	var kv map[string]any
	_ = json.Unmarshal(v.Auth.StorageJSON, &kv)
	if kv["disabled"] != true || kv["unknown"] == nil || v.Auth.ID != "old.json" {
		t.Fatal("lost legacy metadata")
	}
	if _, err := readCredential(v.Auth.StorageJSON); err != nil {
		t.Fatal(err)
	}
}
