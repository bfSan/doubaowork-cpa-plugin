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

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

const (
	firstTurn  = `{"store":true,"messages":[{"role":"user","content":"start"}]}`
	secondTurn = `{"messages":[{"role":"user","content":"start"},{"role":"assistant","content":"answer"},{"role":"user","content":"next"}]}`
	genEnd     = "event: SSE_REPLY_END\ndata: {\"end_type\":3}\n\n"
	genText    = "event: CHUNK_DELTA\ndata: {\"text\":\"answer\"}\n\n"
)

func chatFixture(t *testing.T) pluginapi.ExecutorRequest {
	t.Helper()
	testStore(t)
	forgetConversations("")
	t.Cleanup(func() { forgetConversations(""); clearModelCache() })
	c := testCredential()
	raw, _ := json.Marshal(c)
	storeList(c.UID, fallbackModels())
	return pluginapi.ExecutorRequest{StorageJSON: raw, AuthID: "auth-A", Model: "doubao-auto", Payload: []byte(firstTurn), Headers: http.Header{"X-Session-Id": {"session-A"}}, Metadata: map[string]any{pluginapi.CallerScopeMetadataKey: "caller-A"}}
}

type workWire struct {
	Meta struct {
		ID      string `json:"conversation_id"`
		Local   string `json:"local_conversation_id"`
		Section string `json:"last_section_id"`
		Index   uint64 `json:"last_message_index"`
	} `json:"client_meta"`
	Option   map[string]any `json:"option"`
	Messages []struct {
		Local  string `json:"local_message_id"`
		Role   string `json:"role"`
		Call   string `json:"tool_call_id"`
		Blocks []struct {
			Content struct {
				Text struct {
					Value string `json:"text"`
				} `json:"text_block"`
			} `json:"content"`
		} `json:"content_block"`
	} `json:"messages"`
}

func inspectWire(t *testing.T, r pluginapi.HTTPRequest) workWire {
	t.Helper()
	var b workWire
	if r.Method != "POST" || !strings.HasPrefix(r.URL, webHost+chatCompletionPath+"?") || json.Unmarshal(r.Body, &b) != nil || len(b.Messages) == 0 {
		t.Fatal("unexpected HTTP write")
	}
	for _, s := range []string{"session-A", "caller-A", "请根据下方 JSON", "回复长度预算", "forged-id"} {
		if strings.Contains(string(r.Body), s) {
			t.Fatalf("unexpected metadata or instruction: %s", s)
		}
	}
	return b
}

func nativeReply(local, query string, q, a uint64) string {
	return fmt.Sprintf("event: SSE_ACK\ndata: "+`{"ack_client_meta":{"conversation_id":"38000000000000001","local_conversation_id":%q,"section_id":"77"},"query_list":[{"local_message_id":%q,"question_id":"question","message_index":"%d"}]}`+"\n\n"+
		"event: STREAM_MSG_NOTIFY\ndata: "+`{"meta":{"conversation_id":"38000000000000001","section_id":"77","user_type":2,"index_in_conv":%d}}`+"\n\n", local, query, q, a) + genText + genEnd
}

func TestCreateOnceAndResumeFromAssistant(t *testing.T) {
	req := chatFixture(t)
	var calls int
	var previous string
	sender := fakeSender(func(r pluginapi.HTTPRequest) (pluginapi.HTTPResponse, error) {
		b := inspectWire(t, r)
		calls++
		if len(b.Messages) != 1 || b.Messages[0].Local == previous || b.Option["message_storage_type"] != 0.0 || b.Option["history_messages"] != nil || b.Option["conversation_init_option"].(map[string]any)["need_ack_conversation"] != true {
			t.Fatal("not one native increment")
		}
		previous = b.Messages[0].Local
		text := b.Messages[0].Blocks[0].Content.Text.Value
		if calls == 1 {
			if b.Meta.ID != "" || b.Meta.Index != 0 || !strings.HasPrefix(b.Meta.Local, "local_") || b.Option["need_create_conversation"] != true || b.Option["conversation_init_ext"] == nil || text != "start" {
				t.Fatal("missing creation metadata")
			}
		} else if calls != 2 || b.Meta.ID != "38000000000000001" || b.Meta.Section != "77" || b.Meta.Index != 9007199254740993 || b.Meta.Local != "" || b.Option["need_create_conversation"] != false || b.Option["conversation_init_ext"] != nil || text != "next" || strings.Contains(string(r.Body), `"answer"`) {
			t.Fatal("wrong conversation, history replay or rounded cursor")
		}
		i := uint64(9007199254740990 + 2*calls)
		return pluginapi.HTTPResponse{StatusCode: 200, Body: []byte(nativeReply(b.Meta.Local, previous, i, i+1))}, nil
	})
	for _, body := range []string{firstTurn, secondTurn} {
		req.Payload = []byte(body)
		r, err := execute(req, sender)
		if err != nil || !strings.Contains(string(r.Payload), `"content":"answer"`) {
			t.Fatal("turn failed", err)
		}
	}
	if calls != 2 {
		t.Fatal("extra write")
	}
}

func TestWorkFailsClosed(t *testing.T) {
	req := chatFixture(t)
	clearModelCache()
	sender := fakeSender(func(pluginapi.HTTPRequest) (pluginapi.HTTPResponse, error) {
		t.Fatal("rejected turn performed HTTP")
		return pluginapi.HTTPResponse{}, nil
	})
	const plain = `{"messages":[{"role":"user","content":"start"}]}`
	for _, body := range []string{
		plain, `{"store":false,` + plain[1:], `{"store":null,` + plain[1:],
		`{"store":false,` + firstTurn[1:], `{"temperature":0,` + firstTurn[1:], `{"n":2,` + firstTurn[1:],
		`{"stop":["x"],` + firstTurn[1:], `{"top_p":1,` + firstTurn[1:], `{"seed":42,` + firstTurn[1:],
		`{"response_format":{"type":"json_schema"},` + firstTurn[1:], `{"response_format":{"type":"json_object"},` + firstTurn[1:],
		`{"max_completion_tokens":-1,` + firstTurn[1:], `{"messages":[{"role":"assistant","content":"prefill"}]}`,
		`{"store":true,"messages":[{"role":"user","content":[{"type":"image_url","image_url":"https://example.org/image.png"}]}]}`,
		`{"store":true,"messages":[{"role":"system","content":"sys"},{"role":"user","content":"hi"}]}`,
		`{"store":true,"messages":[{"role":"developer","content":"sys"},{"role":"user","content":"hi"}]}`,
		`{"store":true,"messages":[{"role":"tool","tool_call_id":"unknown","content":"result"}]}`,
		`{"store":true,"messages":[{"role":"user","content":"query"},{"role":"assistant","tool_calls":[{"type":"function","id":"a","function":{"name":"one","arguments":"{}"}}]},{"role":"tool","tool_call_id":"a","content":"one"}]}`,
		`{"tools":[` + weatherTool + `],"tool_choice":"required",` + firstTurn[1:], `{"tools":[` + weatherTool + `],` + firstTurn[1:],
	} {
		req.Payload = []byte(body)
		if _, err := execute(req, sender); statusOf(err) != 400 {
			t.Fatal("not rejected", body, err)
		}
		if _, err := executeStream(req, "callback", "stream", sender); statusOf(err) != 400 {
			t.Fatal("stream not rejected", err)
		}
	}
	req.Payload = []byte(firstTurn)
	for _, original := range []string{plain, `{"store":false}`, `{"store":true,"instructions":"sys"}`, `{"store":true,"system":"sys"}`, `{"store":true,"previous_response_id":"abc"}`, `{"store":true,"tools":[{}]}`, `{"store":true,"functions":[{}]}`} {
		req.OriginalRequest = []byte(original)
		if _, err := execute(req, sender); statusOf(err) != 400 {
			t.Fatal("translation lost guard", err)
		}
	}
	req.OriginalRequest = nil
	if err := configure([]byte("state_dir: " + getConfig().StateDir + "\nread_only: true")); err != nil {
		t.Fatal(err)
	}
	if _, err := execute(req, sender); statusOf(err) != 403 || len(conversations.slots) != 0 {
		t.Fatal("read-only mutation", err)
	}
}

func TestLiteralCloudTurn(t *testing.T) {
	req := chatFixture(t)
	req.Payload = []byte(`{"store":true,"conversation_id":"forged-id","tools":[` + weatherTool + `],"tool_choice":"none","client_meta":{"local_permissions":["forged-id"]},"option":{"general_task_param":{"runtime_type":2}},"messages":[{"role":"user","content":" literal {json} "}]}`)
	_, err := execute(req, fakeSender(func(r pluginapi.HTTPRequest) (pluginapi.HTTPResponse, error) {
		b := inspectWire(t, r)
		task, _ := json.Marshal(b.Option["general_task_param"])
		if string(task) != `{"agent_task_param":{"runtime_type":1},"runtime_type":1}` || b.Meta.ID != "" || b.Messages[0].Blocks[0].Content.Text.Value != " literal {json} " {
			t.Fatal("rewritten or wrong runtime")
		}
		for _, s := range []string{"history_messages", "local_device_id", "client_option", "temperature", `"tools":`, `"tool_choice":`} {
			if strings.Contains(string(r.Body), s) {
				t.Fatal("unverified extension", s)
			}
		}
		return pluginapi.HTTPResponse{StatusCode: 200, Body: []byte(nativeReply(b.Meta.Local, b.Messages[0].Local, 1, 2))}, nil
	}))
	if err != nil {
		t.Fatal(err)
	}
}

func TestDeviceEventInvalidatesTurn(t *testing.T) {
	for _, name := range []string{"DOWNLINK_CMD", "COMMAND", "TOOL_CALL", "AGENT_TOOL_CALL", "AGENT_CMD_CALL"} {
		req := chatFixture(t)
		calls := 0
		sender := fakeSender(func(r pluginapi.HTTPRequest) (pluginapi.HTTPResponse, error) {
			b := inspectWire(t, r)
			calls++
			reply := strings.Replace(nativeReply(b.Meta.Local, b.Messages[0].Local, 1, 2), genEnd, "event: "+name+"\ndata: {}\n\n"+genEnd, 1)
			return pluginapi.HTTPResponse{StatusCode: 200, Body: []byte(reply)}, nil
		})
		if _, err := execute(req, sender); statusOf(err) != 502 {
			t.Fatal(name, err)
		}
		if _, err := execute(req, sender); statusOf(err) != 409 || calls != 1 {
			t.Fatal("retried ambiguous turn", err)
		}
	}
}

func TestNoFallbackOnAmbiguousReply(t *testing.T) {
	for _, failure := range []string{"missing-ack", "foreign-query", "foreign-local", "nested-conflict", "late", "duplicate", "no-position", "stale", "wrong-conversation", "section", "truncated", "empty", "rejected", "after-end"} {
		t.Run(failure, func(t *testing.T) {
			req := chatFixture(t)
			calls := 0
			sender := fakeSender(func(r pluginapi.HTTPRequest) (pluginapi.HTTPResponse, error) {
				calls++
				b := inspectWire(t, r)
				query := b.Messages[0].Local
				s := nativeReply(b.Meta.Local, query, 1, 2)
				ack, rest, _ := strings.Cut(s, "event: STREAM_MSG_NOTIFY")
				switch failure {
				case "missing-ack":
					s = genText + genEnd
				case "foreign-query":
					s = strings.Replace(s, query, "foreign", 1)
				case "foreign-local":
					s = strings.Replace(s, b.Meta.Local, "foreign", 1)
				case "nested-conflict":
					s = strings.Replace(s, `"section_id"`, `"conversation_info":{"conversation_id":"123"},"section_id"`, 1)
				case "late":
					s = genText + s
				case "duplicate":
					s = ack + s
				case "no-position":
					s = ack + genText + genEnd
				case "stale":
					s = nativeReply(b.Meta.Local, query, 2, 2)
				case "wrong-conversation":
					s = ack + "event: STREAM_MSG_NOTIFY" + strings.Replace(rest, "38000000000000001", "987", 1)
				case "section":
					s = strings.Replace(s, `"77"`, `"88"`, 1)
				case "truncated":
					s = strings.TrimSuffix(s, genEnd)
				case "after-end":
					s += genText
				case "empty":
					s = strings.Replace(s, genText, "", 1)
				case "rejected":
					return pluginapi.HTTPResponse{StatusCode: 400, Body: []byte(`{"code":400}`)}, nil
				}
				return pluginapi.HTTPResponse{StatusCode: 200, Body: []byte(s)}, nil
			})
			if _, err := execute(req, sender); err == nil {
				t.Fatal("accepted failed turn")
			}
			req.Payload = []byte(secondTurn)
			if _, err := execute(req, sender); statusOf(err) != 409 || calls != 1 {
				t.Fatal("retried, resumed or replaced uncertain conversation", err)
			}
		})
	}
}

func TestScopedContinuation(t *testing.T) {
	req := chatFixture(t)
	p, release, err := beginRequest(req, nil)
	if err != nil {
		t.Fatal(err)
	}
	if p.Turn.slot == nil {
		t.Fatal("not bound")
	}
	p.commit(&doubaoEvents{cursor: workCursor{"42", "22", 5}}, "answer")
	release()
	req.Payload = []byte(secondTurn)
	for _, name := range []string{"no-signal", "caller", "no-caller", "session", "auth", "uid", "model", "changed", "reset", "no-store", "original-no-store", "ambiguous", "header-case", "body", "match", "expired"} {
		t.Run(name, func(t *testing.T) {
			r := req
			r.Headers = req.Headers.Clone()
			plan := p
			switch name {
			case "no-signal":
				r.Headers = nil
				r.Metadata = map[string]any{"canonical_session_id": "session-A", pluginapi.CallerScopeMetadataKey: "caller-A"}
			case "caller":
				r.Metadata = map[string]any{pluginapi.CallerScopeMetadataKey: "caller-B"}
			case "no-caller":
				r.Metadata = nil
			case "session":
				r.Headers.Set("X-Session-Id", "session-B")
			case "auth":
				r.AuthID = "other"
			case "uid":
				plan.Credential.UID = "another"
			case "model":
				plan.Model.Key = "another"
			case "changed":
				r.Payload = []byte(strings.Replace(secondTurn, "answer", "edit", 1))
			case "reset":
				r.Payload = []byte(firstTurn)
			case "no-store":
				r.Payload = []byte(`{"store":false,` + secondTurn[1:])
			case "original-no-store":
				r.OriginalRequest = []byte(`{"store":false}`)
			case "ambiguous":
				r.Headers.Set("Session-Id", "other")
			case "header-case":
				r.Headers = http.Header{"x-session-id": {"session-A"}}
			case "body":
				r.Headers = nil
				r.Payload = []byte(`{"session_id":"session-A",` + secondTurn[1:])
			case "expired":
				p.Turn.slot.expires = time.Time{}
			}
			plan.Chat, err = parseChatRequest(r.Payload)
			if err != nil {
				t.Fatal(err)
			}
			plan.Turn = newWorkTurn(plan.Chat)
			if err = validateWorkContext(r, plan.Chat); err == nil {
				err = plan.bind(r)
			}
			if name == "match" || name == "body" || name == "header-case" {
				if err != nil || plan.Turn.prior.id != "42" {
					t.Fatal("lost matching conversation")
				}
				plan.Turn.slot.previous = plan.Turn.prior
				plan.Turn.release()
			} else {
				want := 409
				switch name {
				case "no-signal", "no-caller", "no-store", "original-no-store", "ambiguous":
					want = 400
				}
				if statusOf(err) != want || plan.Turn.slot != nil || plan.Turn.prior.id != "" || plan.Turn.local != "" {
					t.Fatal("shared, recreated or silently downgraded conversation", err)
				}
			}
		})
	}
}

func TestConversationExclusiveLease(t *testing.T) {
	r := chatFixture(t)
	p, err := prepareRequest(r, nil)
	if err != nil {
		t.Fatal(err)
	}
	var group sync.WaitGroup
	accepted := make(chan *workTurn, 16)
	for range 16 {
		group.Go(func() {
			plan := p
			plan.Turn = newWorkTurn(p.Chat)
			if err := plan.bind(r); err == nil {
				accepted <- plan.Turn
			} else if statusOf(err) != 409 {
				t.Error(err)
			}
		})
	}
	group.Wait()
	if len(accepted) != 1 {
		t.Fatal("concurrent conversation writes", len(accepted))
	}
	(<-accepted).release()
}

func TestStreamCommitsOnlyAfterDelivery(t *testing.T) {
	t.Run("memory", func(t *testing.T) { checkStreamCommit(t, false) })
	t.Run("restart", func(t *testing.T) { checkStreamCommit(t, true) })
}

func checkStreamCommit(t *testing.T, persist bool) {
	t.Cleanup(func() {
		emitStreamFrame, closeStreamHook, closeStreamErrHook = emitStreamChunk, closeStream, closeStreamWithError
	})
	for _, abort := range []bool{false, true} {
		var req pluginapi.ExecutorRequest
		var cfg []byte
		if persist {
			req, cfg = resumeFixture(t)
		} else {
			req = chatFixture(t)
		}
		p, release, err := beginRequest(req, nil)
		if err != nil {
			t.Fatal(err)
		}
		pump := streamPump{plan: p, writer: newStreamAnswer(p.ModelName, p.Chat), parser: newDoubaoEvents()}
		pump.parser.turn = p.Turn
		sse := nativeReply(p.Turn.local, p.Turn.queries[0], 1, 2)
		sse = strings.Replace(sse, "STREAM_MSG_NOTIFY", "FULL_MSG_NOTIFY", 1)
		sse = strings.Replace(sse, `"meta":`, `"message":`, 1)
		closeStreamHook = func(string, string) {}
		closeStreamErrHook = func(_ string, _ string, e error) { t.Error(e) }
		emitStreamFrame = func(_ string, b []byte) error {
			if p.Turn.slot.previous.id != "" {
				t.Fatal("early commit")
			}
			if abort && strings.Contains(string(b), "[DONE]") {
				return errors.New("closed")
			}
			return nil
		}
		pump.deliver([]doubaoEvent{{Reasoning: "reasoning"}})
		if !pump.deliver(pump.parser.feed([]byte(sse))) {
			t.Fatal("delivery")
		}
		pump.finish()
		release()
		if persist {
			restartChat(t, cfg)
		}
		req.Payload = []byte(secondTurn)
		next, end, err := beginRequest(req, nil)
		if abort {
			if statusOf(err) != 409 {
				t.Fatal("client cancellation advanced state")
			}
			continue
		}
		if err != nil || next.Turn.prior.index != 2 {
			t.Fatal("lost answer or hashed reasoning", err)
		}
		end()
	}
}
