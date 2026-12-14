package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func TestRequestOnlyTools(t *testing.T) {
	dir := testStore(t)
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	for _, action := range []string{"preview", "connector", "native", "discover"} {
		r := (control{}).manage(pluginapi.ManagementRequest{Method: "POST", Path: managementRoot + action, Body: []byte(`{}`)})
		if r.StatusCode != 404 {
			t.Fatalf("obsolete endpoint %s: %d", action, r.StatusCode)
		}
	}
	for _, old := range []string{"", "waiting", "previous-approval"} {
		state := `{"native_approval":"` + old + `","native_connector":{"connector_id":"old-source"},"settings":{"hour":10,"auto":true},"checkins":{"mock":{"date":"2026-12-14","result":"checked"}},"aliases":{"mock":"demo"},"paused":{"mock":true}}`
		path := filepath.Join(dir, "policy.json")
		if err := os.WriteFile(path, []byte(state), 0600); err != nil {
			t.Fatal(err)
		}
		if err := configure([]byte("state_dir: " + dir + "\nnative_connector: ignored\n")); err != nil {
			t.Fatal(err)
		}
		j := policySnapshot()
		b, err := os.ReadFile(path)
		if err != nil || string(b) != state || !j.Settings.Auto || j.Settings.Hour != 10 || j.Checkins["mock"].Result != "checked" || !j.Paused["mock"] || j.Aliases["mock"] != "demo" {
			t.Fatal("policy changed on load")
		}
		for _, choice := range []string{`"auto"`, `"none"`, `"required"`, `{"type":"function","function":{"name":"temperature"}}`} {
			catalog := `[` + strings.Replace(weatherTool, `"name":`, `"strict":true,"name":`, 1) + `]`
			chat, e := parseChatRequest([]byte(`{"messages":[{"role":"user","content":"hello"}],"tools":` + catalog + `,"tool_choice":` + choice + `,"parallel_tool_calls":false,"client_meta":{"local_device_id":"injected"}}`))
			if e != nil || chat.Messages[0].Content != "hello" {
				t.Fatal("expected unmodified user text", e)
			}
			if wire, err := buildUpstreamBody(testCredential(), chat, doubaoModel{}, 0, 0, newWorkTurn(chat)); err == nil || len(wire) > 0 {
				t.Fatal("unbound turn reached Work transport")
			}
			if choice == `"none"` {
				if len(chat.Tools) > 0 || len(chat.Functions) != 0 {
					t.Fatal("disabled catalog disclosed")
				}
			} else if string(chat.Tools) != catalog || string(chat.Choice) != choice || chat.Parallel == nil || *chat.Parallel {
				t.Fatal("tool options changed")
			}
		}
	}
}

func TestStructuredCallsOnly(t *testing.T) {
	chat, err := parseChatRequest([]byte(`{"messages":[{"role":"user","content":"weather"}],"tools":[` + weatherTool + `],"tool_choice":"required","parallel_tool_calls":false}`))
	if err != nil {
		t.Fatal(err)
	}
	call := chatToolCall{ID: "call_a", Type: "function"}
	call.Function.Name = "temperature"
	call.Function.Arguments = `{ "place":"A", "meta":[{"n":9007199254740993}] }`
	calls := []chatToolCall{call}
	if _, e := decodeReply(goodCall, chat, nil); e == nil {
		t.Fatal("text satisfied required tool")
	}
	for _, args := range []string{`{}`, `null`, `{"place":1,"place":2}`, `{"place":[{"n":1,"n":2}]}`, `{"place":"X"} {}`} {
		bad := call
		bad.Function.Arguments = args
		if chat.checkCalls([]chatToolCall{bad}) == nil {
			t.Fatal("accepted invalid arguments")
		}
	}
	other := call
	other.ID = "call_b"
	if chat.checkCalls([]chatToolCall{call, other}) == nil {
		t.Fatal("unexpected parallel call")
	}
	other.Function.Name = "undeclared"
	if chat.checkCalls([]chatToolCall{other}) == nil || (parsedChatRequest{}).checkCalls(calls) == nil {
		t.Fatal("accepted undeclared calls")
	}
	chat.Parallel = nil
	if chat.checkCalls([]chatToolCall{call, call}) == nil {
		t.Fatal("duplicate call id")
	}
	chat.Named = "other"
	if chat.checkCalls(calls) == nil {
		t.Fatal("ignored named choice")
	}
	chat.Named = ""
	data, _ := json.Marshal(map[string]any{"end_type": 3, "tool_calls": calls})
	ack := "event: SSE_ACK\ndata: {\"query_list\":[{\"local_message_id\":\"local_test\",\"question_id\":\"q1\"}]}\n\n"
	end := "event: SSE_REPLY_END\ndata: " + string(data) + "\n\n"
	for _, raw := range []string{end, strings.Replace(ack, "local_test", "other", 1) + end, ack + end + end, ack + "event: DOWNLINK_CMD\ndata: {}\n\n", ack + strings.Replace(end, "SSE_REPLY_END", "CHUNK_DELTA", 1)} {
		p := newDoubaoEvents()
		p.turn = &workTurn{queries: []string{"local_test"}}
		events := p.feed([]byte(raw))
		if len(events) == 0 || events[len(events)-1].Err == nil {
			t.Fatal("accepted unmatched or incomplete call")
		}
	}
	p := newDoubaoEvents()
	plan, release, err := beginRequest(chatFixture(t), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	p.turn = plan.Turn
	reply := strings.Replace(nativeReply(p.turn.local, p.turn.queries[0], 1, 2), genEnd, end, 1)
	refused := false
	for _, b := range []byte(reply) {
		for _, ev := range p.feed([]byte{b}) {
			if ev.Err != nil {
				if ev.Err.Code != "invalid_tool_call" {
					t.Fatal(ev.Err)
				}
				refused = true
			}
		}
	}
	if p.finished || !refused {
		t.Fatal("undeclared Work tool call accepted")
	}
	w := newStreamAnswer("demo", chat)
	w.calls = calls
	frames, e := w.finishFrames()
	if e != nil || len(frames) != 3 || !strings.Contains(string(frames[0]), "9007199254740993") || !strings.Contains(string(frames[1]), `"finish_reason":"tool_calls"`) || string(frames[2]) != "data: [DONE]\n\n" {
		t.Fatal("invalid tool stream", e)
	}
}
