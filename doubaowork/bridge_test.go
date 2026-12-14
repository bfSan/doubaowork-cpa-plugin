package main

import (
	"encoding/json"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	"strings"
	"testing"
)

const weatherTool = `{"type":"function","function":{"name":"temperature","parameters":{"type":"object","required":["place"]}}}`
const goodCall = `<doubao_tool_call>{"name":"temperature","arguments":{"place":"A"}}</doubao_tool_call>`

func TestToolHistoryWithoutTextBridge(t *testing.T) {
	chat, e := parseChatRequest([]byte(`{"messages":[{"role":"user","content":"compare"}],"tools":[` + weatherTool + `],"tool_choice":"auto"}`))
	if e != nil || chat.Messages[0].Content != "compare" {
		t.Fatal("tool in prompt", e)
	}
	var first chatToolCall
	first.ID = "a"
	first.Function.Name = "temperature"
	first.Function.Arguments = `{"place":"A"}`
	second := first
	second.ID = "b"
	history := []normalizedMessage{{Role: "assistant", ToolCalls: []chatToolCall{first, second}}, {Role: "tool", ToolCallID: "b", Content: "15"}, {Role: "tool", ToolCallID: "a", Content: "22"}}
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
	batch := goodCall + goodCall
	for i := 0; i <= len(batch); i++ {
		w := newStreamAnswer("demo", chat)
		frames := w.frames(doubaoEvent{Content: batch[:i]})
		frames = append(frames, w.frames(doubaoEvent{Content: batch[i:]})...)
		end, e := w.finishFrames()
		if e != nil {
			t.Fatal(e)
		}
		for _, f := range append(frames, end...) {
			if strings.Contains(string(f), `"tool_calls"`) {
				t.Fatal("text created tool calls")
			}
		}
	}
}
func TestStrictStreamEndAndRedaction(t *testing.T) {
	const delta = "event: CHUNK_DELTA\ndata: {\"text\":\"result\"}\n\n"
	const done = "event: SSE_REPLY_END\ndata: {\"end_type\":1,\"msg_finish_attr\":{\"brief\":\"result\"}}\n\n"
	for _, v := range []struct {
		s  string
		ok bool
	}{{delta, false}, {delta + done, false}, {done, false}, {done + genEnd, false}, {delta + done + genEnd, true}, {done + delta + genEnd, true}, {delta + genEnd + genEnd, true}, {delta + "event: CHUNK_DELTA\ndata: {\n\n" + done + genEnd, false}} {
		n := 0
		resp, err := execute(chatFixture(t), fakeSender(func(req pluginapi.HTTPRequest) (pluginapi.HTTPResponse, error) {
			n++
			b := inspectWire(t, req)
			prefix := strings.TrimSuffix(nativeReply(b.Meta.Local, b.Messages[0].Local, 1, 2), genText+genEnd)
			return pluginapi.HTTPResponse{StatusCode: 200, Body: []byte(prefix + v.s)}, nil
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

func TestReplyFinishIsIdempotent(t *testing.T) {
	plan, release, err := beginRequest(chatFixture(t), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	const msg = "event: SSE_REPLY_END\ndata: {\"end_type\":1,\"msg_finish_attr\":{\"brief\":\"never emit\"}}\n\n"
	const answer = "event: SSE_REPLY_END\ndata: {\"end_type\":2,\"answer_finish_attr\":{\"has_suggest\":false}}\n\n"
	for _, order := range []string{msg + answer + genEnd, msg + genEnd + answer, genEnd + msg + answer, msg + answer + genEnd + genEnd} {
		sse := strings.TrimSuffix(nativeReply(plan.Turn.local, plan.Turn.queries[0], 1, 2), genEnd) + order
		for _, width := range []int{1, len(sse)} {
			p := newDoubaoEvents()
			p.turn = plan.Turn
			var events []doubaoEvent
			for i := 0; i < len(sse); i += width {
				events = append(events, p.feed([]byte(sse[i:min(i+width, len(sse))]))...)
			}
			events = append(events, p.flush()...)
			if len(events) != 2 || events[0] != (doubaoEvent{Content: "answer"}) || events[1] != (doubaoEvent{Done: true}) || p.cursor.index != 2 {
				t.Fatalf("expected exactly one reply and finish; got %+v", events)
			}
		}
	}
}

func TestRejectConflictingEndTail(t *testing.T) {
	for _, extra := range []string{`{"end_type":3,"conversation_id":"123"}`, `{"end_type":1,"section_id":"88"}`, `{"end_type":2,"text":"late"}`, `{"end_type":3,"error_code":710020202}`, `{"end_type":3,"tool_calls":[{}]}`, `{"end_type":3,"meta":{"user_type":2,"index_in_conv":99}}`, `{"end_type":4}`, `{}`} {
		req := chatFixture(t)
		_, err := execute(req, fakeSender(func(r pluginapi.HTTPRequest) (pluginapi.HTTPResponse, error) {
			b := inspectWire(t, r)
			sse := nativeReply(b.Meta.Local, b.Messages[0].Local, 1, 2) + "event: SSE_REPLY_END\ndata: " + extra + "\n\n"
			return pluginapi.HTTPResponse{StatusCode: 200, Body: []byte(sse)}, nil
		}))
		if err == nil {
			t.Fatal("accepted conflicting end marker", extra)
		}
		req.Payload = []byte(secondTurn)
		if _, _, err := beginRequest(req, nil); statusOf(err) != 409 {
			t.Fatal("advanced session despite conflicting tail", err)
		}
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
