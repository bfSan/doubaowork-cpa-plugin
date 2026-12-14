package main

import (
	"encoding/json"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func TestStopOnBlockedSecondaryReads(t *testing.T) {
	testStore(t)
	for i, tc := range []struct {
		status, want int
		body         string
	}{{401, 401, `{}`}, {403, 403, `{}`}, {429, 429, `{}`}, {200, 403, `{"code":710022004}`}, {200, 401, `{"error_code":710012001}`}, {200, 502, `<html/>`}} {
		c := testCredential()
		c.UID += string(rune('a' + i))
		raw, _ := json.Marshal(c)
		calls := 0
		sender := fakeSender(func(r pluginapi.HTTPRequest) (pluginapi.HTTPResponse, error) {
			calls++
			if calls == 1 {
				return pluginapi.HTTPResponse{StatusCode: 200, Body: []byte(`{"code":0,"data":{"quota_remaining_amount":"20"}}`)}, nil
			}
			return pluginapi.HTTPResponse{StatusCode: tc.status, Body: []byte(tc.body)}, nil
		})
		_, err := quotaFetch(pluginapi.QuotaFetchRequest{StorageJSON: raw}, sender)
		if calls != 2 || statusOf(err) != tc.want || !observation(c.UID).Stale {
			t.Fatalf("secondary %d: status=%d calls=%d", i, statusOf(err), calls)
		}
		if tc.want != 502 {
			if statusOf(guardSession(c)) != tc.want {
				t.Fatal("blocked account was usable")
			}
			_, _ = reloadModels(sender, c)
			if calls != 2 {
				t.Fatal("catalog probed a blocked account")
			}
		}
	}
}
func TestQuotaEvidence(t *testing.T) {
	for _, v := range []string{" null ", `""`, `-1`, `"NaN"`, `"-Inf"`} {
		if _, ok := parseQuotaNumber(json.RawMessage(v)); ok {
			t.Fatal("invalid amount accepted")
		}
	}
	now := time.Unix(2000, 0)
	window := doubaoWindowLimit{TotalAmount: json.RawMessage(`10`), UsedAmount: json.RawMessage(`10`), EndTime: json.RawMessage(`3000`)}
	summary := doubaoQuotaSummaryData{WindowLimitSection: &doubaoLimitSection{WindowLimitGroups: []doubaoLimitGroup{{FeatureGroup: "monthly_quota", WindowLimits: []doubaoWindowLimit{window}}}}}
	if exhausted, known := balanceState(summary, now); !known || !exhausted {
		t.Fatal("did not detect exhaustion")
	}
	if _, known := balanceState(summary, time.Unix(4000, 0)); known {
		t.Fatal("counted expired window")
	}
	summary.QuotaRemainingAmount = json.RawMessage(`10`)
	if _, known := balanceState(summary, now); known {
		t.Fatal("conflicting evidence allowed unpause")
	}
}
func TestStrictHistoryAndEmptyResponses(t *testing.T) {
	for _, body := range []string{`{"messages":[{"role":"user","content":"hello"}],"tool_choice":42}`, `{"messages":[{"role":"user","content":"hello"}],"tool_choice":{"type":"unknown","function":{"name":"x"}}}`, `{"messages":[{"role":"user","content":[{"type":"text","text":"ok"},{"type":"audio"}]}]}`, `{"messages":[null]}`, `{"messages":[{"role":"user","content":{}}]}`, `{"messages":[{"role":"user","content":"test","tool_call_id":"other"}]}`} {
		if _, err := parseChatRequest([]byte(body)); err == nil {
			t.Fatal("silent data loss")
		}
	}
	for _, ev := range []doubaoEvent{{Reasoning: "thinking"}, {Content: "  "}} {
		w := newStreamAnswer("sample", parsedChatRequest{})
		w.frames(ev)
		if frames, f := w.finishFrames(); f == nil || len(frames) > 0 {
			t.Fatal("empty answer reported success")
		}
	}
}
func TestFileConflictPreventsAnyWrite(t *testing.T) {
	c := testCredential()
	raw, _ := json.Marshal(c)
	other := testCredential()
	other.UID = "another"
	old, _ := json.Marshal(other)
	files := map[string][]byte{authFor(c).FileName: old}
	ctl := testControl(t, files)
	if _, _, err := ctl.importNew([]json.RawMessage{raw}); err == nil {
		t.Fatal("import overwrote file")
	}
	if _, err := ctl.mergeLogin(authFor(c)); err == nil {
		t.Fatal("login overwrote file")
	}
}
func TestAttachmentProtocolSynthetic(t *testing.T) {
	testStore(t)
	c := testCredential()
	raw, _ := json.Marshal(c)
	models := fallbackModels()
	for i := range models {
		models[i].Vision = true
	}
	storeList(c.UID, models)
	payload := []byte(`{"messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"data:image/png;base64,iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAwMCAO+jRZkAAAAASUVORK5CYII="}},{"type":"text","text":"describe"}]}]}`)
	n := 0
	sender := fakeSender(func(r pluginapi.HTTPRequest) (pluginapi.HTTPResponse, error) {
		n++
		u, _ := url.Parse(r.URL)
		if (u.Host == "www.doubao.com") != (r.Headers.Get("Cookie") != "") {
			t.Fatal("credential scope crossed")
		}
		var resp string
		switch {
		case u.Path == "/alice/resource/prepare_upload":
			resp = `{"code":0,"data":{"upload_host":"imagex.bytedanceapi.com","service_id":"abc","upload_auth_token":{"access_key":"fixture","secret_key":"fixture","session_token":"fixture"}}}`
		case u.Query().Get("Action") == "ApplyImageUpload":
			resp = `{"Result":{"UploadAddress":{"SessionKey":"test","UploadHosts":["fixture.byteimg.com"],"StoreInfos":[{"StoreUri":"abc/test","Auth":"fixture"}]}}}`
		case u.Path == "/upload/v1/abc/test":
			resp = `{"code":2000}`
		case u.Query().Get("Action") == "CommitImageUpload":
			resp = `{"Result":{"Results":[{"UriStatus":2000}]}}`
		case u.Path == "/alice/resource/register":
			resp = `{"code":0,"data":{"abc/test":{"resource_id":"test"}}}`
		default:
			t.Fatal("unexpected upload request")
		}
		return pluginapi.HTTPResponse{StatusCode: 200, Body: []byte(resp)}, nil
	})
	_, err := prepareRequest(pluginapi.ExecutorRequest{StorageJSON: raw, Model: "doubao-auto", Payload: payload}, sender)
	if statusOf(err) != 400 || n != 0 {
		t.Fatal("text route started an attachment upload")
	}
	images, err := prepareImages(payload, c, sender)
	if err != nil || n != 5 || len(images) != 1 {
		t.Fatalf("upload steps=%d, err=%v", n, err)
	}
	att, _ := json.Marshal(images[0].Attachment())
	if !strings.Contains(string(att), `"uri":"abc/test"`) || strings.Contains(string(att), "base64,") {
		t.Fatal("invalid attachment")
	}
}
