package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

type fakeSender func(pluginapi.HTTPRequest) (pluginapi.HTTPResponse, error)

func (f fakeSender) Do(req pluginapi.HTTPRequest) (pluginapi.HTTPResponse, error) {
	return f(req)
}

func testCredential() credential {
	return credential{
		Type:      credentialProvider,
		UID:       "807479124698004",
		Name:      "Tester",
		BotID:     defaultBotID,
		Country:   "CN",
		DeviceID:  "788764693394328",
		InstallID: "788764692595624",
		WebID:     "788764693394328",
		TTWid:     "1%7Ctest-ttwid",
		Cookies: []cookieRecord{
			{Name: "sessionid", Value: "sess-val-1", Domain: ".doubao.com", Path: "/", Expires: time.Now().Add(30 * 24 * time.Hour).Unix(), Secure: true},
			{Name: "sessionid_ss", Value: "sess-val-1", Domain: ".doubao.com", Path: "/", Expires: time.Now().Add(30 * 24 * time.Hour).Unix(), Secure: true},
			{Name: "passport_csrf_token", Value: "csrf-val-1", Domain: ".doubao.com", Path: "/"},
			{Name: "ttwid", Value: "1%7Ctest-ttwid", Domain: ".doubao.com", Path: "/"},
		},
	}
}

func TestAidSignDeterministicAndUTCNoon(t *testing.T) {
	t1 := time.Date(2026, 11, 27, 0, 5, 0, 0, time.UTC)
	t2 := time.Date(2026, 11, 27, 23, 55, 0, 0, time.UTC)
	ts1, sig1 := aidSign(cliAID, passportGetQRPath, cliAppKey, t1)
	ts2, sig2 := aidSign(cliAID, passportGetQRPath, cliAppKey, t2)
	if ts1 != ts2 || sig1 != sig2 {
		t.Fatalf("same UTC day produced different signatures: (%s,%s) vs (%s,%s)", ts1, sig1, ts2, sig2)
	}
	if ts1 != "1795780800" {
		t.Fatalf("ts = %s, want 1795780800", ts1)
	}
	if len(sig1) != 64 {
		t.Fatalf("sig len = %d, want 64 hex chars", len(sig1))
	}
	_, sigOther := aidSign(cliAID, passportCheckQRPath, cliAppKey, t1)
	if sigOther == sig1 {
		t.Fatal("different paths produced identical signatures")
	}
}

func TestCookieParsingMergingAndHeaderMatching(t *testing.T) {
	now := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)
	hdr := http.Header{
		"Set-Cookie": {
			"sessionid=abc123; Domain=.doubao.com; Path=/; Max-Age=3600; HttpOnly; Secure",
			"ttwid=tw-1; Domain=.doubao.com; Path=/",
			"expired_one=old; Domain=.doubao.com; Path=/; Max-Age=0",
		},
	}
	parsed := parseSetCookieHeaders(hdr, "https://accounts.doubao.com/passport/web/check_qrconnect/", now)
	merged := mergeCookies(nil, parsed, now)
	if len(merged) != 2 {
		t.Fatalf("merged len = %d, want 2: %#v", len(merged), merged)
	}
	header := cookieHeaderFor(merged, "https://www.doubao.com/chat/completion", now)
	if !strings.Contains(header, "sessionid=abc123") || !strings.Contains(header, "ttwid=tw-1") {
		t.Fatalf("cookie header = %q", header)
	}
	if other := cookieHeaderFor(merged, "https://example.com/", now); other != "" {
		t.Fatalf("leaked cookies to foreign domain: %q", other)
	}
	if exp := earliestSessionExpiry(merged); exp != now.Unix()+3600 {
		t.Fatalf("earliestSessionExpiry = %d, want %d", exp, now.Unix()+3600)
	}
}

func TestStartAndPollQRLoginLifecycle(t *testing.T) {
	t.Cleanup(func() {
		closeAllFlows()
		nowFunc = time.Now
		_ = configure(nil)
	})
	baseNow := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)
	nowFunc = func() time.Time { return baseNow }

	qrPNG1 := []byte("\x89PNG\r\n\x1a\nfirst-qr")
	qrPNG2 := []byte("\x89PNG\r\n\x1a\nsecond-qr")
	qrCalls := 0
	pollCalls := 0

	sender := fakeSender(func(req pluginapi.HTTPRequest) (pluginapi.HTTPResponse, error) {
		switch {
		case strings.Contains(req.URL, deviceRegisterPath):
			return pluginapi.HTTPResponse{
				StatusCode: 200,
				Body:       []byte(`{"device_id_str":"788764693394328","install_id_str":"788764692595624"}`),
			}, nil
		case strings.Contains(req.URL, ttwidRegisterPath):
			return pluginapi.HTTPResponse{
				StatusCode: 200,
				Headers:    http.Header{"Set-Cookie": {"ttwid=1%7Cmock-ttwid; Domain=.doubao.com; Path=/"}},
				Body:       []byte(`{"status_code":0}`),
			}, nil
		case strings.Contains(req.URL, passportGetQRPath):
			if req.Headers.Get("x-tt-passport-aid-sign") == "" {
				t.Error("get_qrcode missing x-tt-passport-aid-sign")
			}
			qrCalls++
			png := qrPNG1
			tok := "tok-1"
			if qrCalls > 1 {
				png = qrPNG2
				tok = "tok-2"
			}
			body, _ := json.Marshal(map[string]any{
				"message": "success",
				"data": map[string]any{
					"qrcode":      "data:image/png;base64," + base64.StdEncoding.EncodeToString(png),
					"token":       tok,
					"expire_time": baseNow.Unix() + 60,
				},
			})
			return pluginapi.HTTPResponse{
				StatusCode: 200,
				Headers:    http.Header{"Set-Cookie": {"passport_csrf_token=csrf-123; Domain=.doubao.com; Path=/"}},
				Body:       body,
			}, nil
		case strings.Contains(req.URL, passportCheckQRPath):
			if req.Headers.Get("x-tt-passport-csrf-token") != "csrf-123" {
				t.Errorf("csrf header = %q, want csrf-123", req.Headers.Get("x-tt-passport-csrf-token"))
			}
			pollCalls++
			switch pollCalls {
			case 1:
				return pluginapi.HTTPResponse{StatusCode: 200, Body: []byte(`{"data":{"status":"new"}}`)}, nil
			case 2:
				return pluginapi.HTTPResponse{StatusCode: 200, Body: []byte(`{"data":{"status":"scanned"}}`)}, nil
			case 3:
				return pluginapi.HTTPResponse{StatusCode: 200, Body: []byte(`{"data":{"status":"expired"}}`)}, nil
			default:
				if !strings.Contains(req.URL, "token=tok-2") {
					t.Errorf("expected refreshed token tok-2 in poll URL, got %s", req.URL)
				}
				return pluginapi.HTTPResponse{
					StatusCode: 200,
					Headers: http.Header{
						"Set-Cookie": {
							"sessionid=live-sess-1; Domain=.doubao.com; Path=/; Max-Age=5184000; Secure",
							"sessionid_ss=live-sess-1; Domain=.doubao.com; Path=/; Max-Age=5184000; Secure",
						},
					},
					Body: []byte(`{"data":{"status":"confirmed","redirect_url":"https://www.doubao.com"}}`),
				}, nil
			}
		case strings.Contains(req.URL, passportAccountInfoPath):
			return pluginapi.HTTPResponse{
				StatusCode: 200,
				Body:       []byte(`{"message":"success","data":{"user_id_str":"807479124698004","screen_name":"DoubaoUser","is_visitor_account":false}}`),
			}, nil
		case strings.Contains(req.URL, userLaunchPath):
			return pluginapi.HTTPResponse{
				StatusCode: 200,
				Body:       []byte(`{"code":0,"data":{"assistant_bot_id":"7338286299411103781","country":"CN","config":{"web_id":"788764693394328"}}}`),
			}, nil
		default:
			t.Fatalf("unexpected request: %s %s", req.Method, req.URL)
			return pluginapi.HTTPResponse{}, nil
		}
	})

	authDir := t.TempDir()
	startResp, err := startLogin(pluginapi.AuthLoginStartRequest{
		Provider: credentialProvider,
		BaseURL:  "http://127.0.0.1:8317/v8/management/oauth/callback",
		Host:     pluginapi.HostConfigSummary{AuthDir: authDir},
	}, sender)
	if err != nil {
		t.Fatalf("startLogin error: %v", err)
	}
	if startResp.Provider != credentialProvider || startResp.State == "" || len(startResp.State) > maxStateLength {
		t.Fatalf("unexpected startResp: %#v", startResp)
	}
	u, err := url.Parse(startResp.URL)
	if err != nil || u.Scheme != "" || u.Host != "" || u.Path != resourcePrefix+"/qr" {
		t.Fatalf("unexpected QR URL for loopback BaseURL: %s", startResp.URL)
	}
	if strings.Contains(startResp.URL, "127.0.0.1") {
		t.Fatalf("QR URL must not hardcode loopback address: %s", startResp.URL)
	}
	flowID := u.Query().Get("flow")
	if len(flowID) != 32 {
		t.Fatalf("flowID = %q", flowID)
	}

	// Verify passive QR resources serve HTML, PNG, and status JSON without secrets.
	qrPage, _ := handleManagementResource(pluginapi.ManagementRequest{
		Method: "GET", Path: resourcePrefix + "/qr", Query: url.Values{"flow": {flowID}},
	})
	if qrPage.StatusCode != 200 || !strings.Contains(string(qrPage.Body), "./qr-image?flow="+flowID) {
		t.Fatalf("qrPage status=%d", qrPage.StatusCode)
	}
	if strings.Contains(string(qrPage.Body), "location.pathname") {
		t.Fatal("QR HTML script must not reference location.pathname")
	}
	qrImg, _ := handleManagementResource(pluginapi.ManagementRequest{
		Method: "GET", Path: resourcePrefix + "/qr-image", Query: url.Values{"flow": {flowID}},
	})
	if qrImg.StatusCode != 200 || !bytes.Equal(qrImg.Body, qrPNG1) {
		t.Fatalf("qrImg status=%d len=%d", qrImg.StatusCode, len(qrImg.Body))
	}

	// Poll 1: new -> pending
	p1, err := pollLogin(pluginapi.AuthLoginPollRequest{State: startResp.State, Host: pluginapi.HostConfigSummary{AuthDir: authDir}}, sender)
	if err != nil || p1.Status != pluginapi.AuthLoginStatusPending {
		t.Fatalf("poll 1 = %#v, err=%v", p1, err)
	}
	// Poll 2: scanned -> pending + status reflects scanned
	p2, err := pollLogin(pluginapi.AuthLoginPollRequest{State: startResp.State, Host: pluginapi.HostConfigSummary{AuthDir: authDir}}, sender)
	if err != nil || p2.Status != pluginapi.AuthLoginStatusPending {
		t.Fatalf("poll 2 = %#v, err=%v", p2, err)
	}
	stResp, _ := handleManagementResource(pluginapi.ManagementRequest{
		Method: "GET", Path: resourcePrefix + "/qr-status", Query: url.Values{"flow": {flowID}},
	})
	if stResp.StatusCode != 200 || !strings.Contains(string(stResp.Body), `"status":"scanned"`) {
		t.Fatalf("qr-status = %d %s", stResp.StatusCode, string(stResp.Body))
	}
	if strings.Contains(string(stResp.Body), "tok-1") || strings.Contains(string(stResp.Body), "csrf") {
		t.Fatalf("qr-status leaked secret: %s", string(stResp.Body))
	}

	// Poll 3: expired -> auto-refreshes QR to version 2 and stays pending
	p3, err := pollLogin(pluginapi.AuthLoginPollRequest{State: startResp.State, Host: pluginapi.HostConfigSummary{AuthDir: authDir}}, sender)
	if err != nil || p3.Status != pluginapi.AuthLoginStatusPending {
		t.Fatalf("poll 3 = %#v, err=%v", p3, err)
	}
	qrImg2, _ := handleManagementResource(pluginapi.ManagementRequest{
		Method: "GET", Path: resourcePrefix + "/qr-image", Query: url.Values{"flow": {flowID}},
	})
	if qrImg2.StatusCode != 200 || !bytes.Equal(qrImg2.Body, qrPNG2) {
		t.Fatalf("refreshed qrImg2 status=%d", qrImg2.StatusCode)
	}

	// Poll 4: confirmed -> returns AuthData and scrubs flow secrets
	p4, err := pollLogin(pluginapi.AuthLoginPollRequest{State: startResp.State, Host: pluginapi.HostConfigSummary{AuthDir: authDir}}, sender)
	if err != nil || p4.Status != pluginapi.AuthLoginStatusSuccess {
		t.Fatalf("poll 4 = %#v, err=%v", p4, err)
	}
	if p4.Auth.Provider != credentialProvider || p4.Auth.Label != "DoubaoUser" || !strings.HasPrefix(p4.Auth.ID, "doubaowork-") {
		t.Fatalf("auth = %#v", p4.Auth)
	}
	if p4.Auth.Metadata["oauth_provider"] != credentialProvider || p4.Auth.Metadata["type"] != credentialProvider {
		t.Fatalf("metadata = %#v", p4.Auth.Metadata)
	}
	// QR image bytes are scrubbed immediately after completion.
	qrImgAfter, _ := handleManagementResource(pluginapi.ManagementRequest{
		Method: "GET", Path: resourcePrefix + "/qr-image", Query: url.Values{"flow": {flowID}},
	})
	if qrImgAfter.StatusCode != 404 {
		t.Fatalf("qrImgAfter status = %d, want 404", qrImgAfter.StatusCode)
	}
}

func TestParseAuthPreservesHostMetadata(t *testing.T) {
	c := testCredential()
	rawCred, _ := json.Marshal(c)
	var combined map[string]any
	_ = json.Unmarshal(rawCred, &combined)
	combined["note"] = "work account"
	combined["prefix"] = "db"
	combined["priority"] = 5
	combined["proxy_url"] = "http://127.0.0.1:7890"
	raw, _ := json.Marshal(combined)

	resp := parseAuth(pluginapi.AuthParseRequest{
		Provider: credentialProvider,
		FileName: "doubaowork-abc123.json",
		RawJSON:  raw,
	})
	if !resp.Handled {
		t.Fatal("parseAuth did not handle doubaowork credential")
	}
	if resp.Auth.Prefix != "db" || resp.Auth.ProxyURL != "http://127.0.0.1:7890" || resp.Auth.Metadata["note"] != "work account" || resp.Auth.Metadata["prefix"] != "db" || resp.Auth.Metadata["proxy_url"] != "http://127.0.0.1:7890" {
		t.Fatalf("host metadata dropped: %#v", resp.Auth.Metadata)
	}
	if _, leaked := resp.Auth.Metadata["cookies"]; leaked {
		t.Fatal("credential storage key cookies leaked into metadata")
	}
	if resp.Auth.Metadata["oauth_provider"] != credentialProvider {
		t.Fatalf("oauth_provider = %v", resp.Auth.Metadata["oauth_provider"])
	}
}

func TestRefreshCredentialAndExpired(t *testing.T) {
	testStore(t)
	c := testCredential()
	raw, _ := json.Marshal(c)

	okSender := fakeSender(func(req pluginapi.HTTPRequest) (pluginapi.HTTPResponse, error) {
		switch {
		case strings.Contains(req.URL, passportTokenBeatPath):
			return pluginapi.HTTPResponse{
				StatusCode: 200,
				Headers:    http.Header{"Set-Cookie": {"sessionid=refreshed-sess; Domain=.doubao.com; Path=/; Max-Age=5184000; Secure"}},
				Body:       []byte(`{"data":null,"message":"success"}`),
			}, nil
		case strings.Contains(req.URL, passportAccountInfoPath):
			return pluginapi.HTTPResponse{
				StatusCode: 200,
				Body:       []byte(`{"message":"success","data":{"user_id_str":"807479124698004","screen_name":"RenamedUser","is_visitor_account":false}}`),
			}, nil
		default:
			t.Fatalf("unexpected refresh call: %s", req.URL)
			return pluginapi.HTTPResponse{}, nil
		}
	})

	refreshed, err := refreshCredential(pluginapi.AuthRefreshRequest{
		AuthID:      "doubaowork-test.json",
		StorageJSON: raw,
		Metadata:    map[string]any{"note": "keep-me"},
	}, okSender)
	if err != nil {
		t.Fatalf("refreshCredential error: %v", err)
	}
	if refreshed.Auth.Label != "RenamedUser" || refreshed.Auth.Metadata["note"] != "keep-me" {
		t.Fatalf("refreshed auth = %#v", refreshed.Auth)
	}
	updated, err := readCredential(refreshed.Auth.StorageJSON)
	if err != nil || findCookie(updated.Cookies, "sessionid") != "refreshed-sess" {
		t.Fatalf("updated credential cookie not persisted: %v", err)
	}

	expiredSender := fakeSender(func(req pluginapi.HTTPRequest) (pluginapi.HTTPResponse, error) {
		if strings.Contains(req.URL, passportTokenBeatPath) {
			return pluginapi.HTTPResponse{StatusCode: 200, Body: []byte(`{}`)}, nil
		}
		return pluginapi.HTTPResponse{
			StatusCode: 200,
			Body:       []byte(`{"message":"success","data":{"is_visitor_account":true,"user_id_str":""}}`),
		}, nil
	})
	_, err = refreshCredential(pluginapi.AuthRefreshRequest{
		AuthID:      "doubaowork-expired.json",
		StorageJSON: raw,
	}, expiredSender)
	if _, ok := err.(*expiredError); !ok {
		t.Fatalf("expected *expiredError, got %T: %v", err, err)
	}
}

func TestQRPageURLResolutionAndProxySafety(t *testing.T) {
	t.Cleanup(func() { _ = configure(nil) })
	flowID := strings.Repeat("a", 32)
	wantRel := resourcePrefix + "/qr?flow=" + flowID

	// Default with loopback or empty BaseURL never emits 127.0.0.1/localhost.
	for _, base := range []string{
		"",
		"http://127.0.0.1:8317/v8/management/oauth/callback",
		"https://127.0.0.2:8317/v0/management/oauth-callback",
		"http://localhost:8317/v8/management/oauth/callback",
		"http://sub.localhost:8317/v8/management/oauth/callback",
		"http://[::1]:8317/v8/management/oauth/callback",
		"http://0.0.0.0:8317/v8/management/oauth/callback",
	} {
		if got := qrPageURL(base, nil, flowID); got != wantRel {
			t.Fatalf("qrPageURL(%q) = %q, want %q", base, got, wantRel)
		}
	}

	// Non-loopback host (domain, LAN IP, or reverse proxy subpath) is preserved.
	for _, tc := range []struct {
		base string
		want string
	}{
		{"https://cpa.example.com/v8/management/oauth/callback", "https://cpa.example.com" + wantRel},
		{"https://example.com/proxy/cpa/v8/management/oauth/callback", "https://example.com/proxy/cpa" + wantRel},
		{"http://192.168.1.50:8317/v0/management/oauth-callback", "http://192.168.1.50:8317" + wantRel},
	} {
		if got := qrPageURL(tc.base, nil, flowID); got != tc.want {
			t.Fatalf("qrPageURL(%q) = %q, want %q", tc.base, got, tc.want)
		}
	}

	// Per-request metadata override works and rejects invalid values.
	if got := qrPageURL("http://127.0.0.1:8317/v8/management/oauth/callback", map[string]any{"public_base_url": "/api/v1/plugin-host"}, flowID); got != "/api/v1/plugin-host"+wantRel {
		t.Fatalf("metadata root-relative override = %q", got)
	}
	if got := qrPageURL("http://127.0.0.1:8317/v8/management/oauth/callback", map[string]any{"public_base_url": "//evil.example"}, flowID); got != wantRel {
		t.Fatalf("invalid metadata override leaked: %q", got)
	}

	// Configured public_base_url supports root-relative prefixes, absolute URLs,
	// and avoids duplicating resourcePrefix if already included.
	for _, tc := range []struct {
		cfg  string
		want string
	}{
		{"public_base_url: /api/v1/plugin-host/\n", "/api/v1/plugin-host" + wantRel},
		{"public_base_url: /omc/api/v1/plugin-host\n", "/omc/api/v1/plugin-host" + wantRel},
		{"public_base_url: /\n", wantRel},
		{"public_base_url: https://omc.example.com/api/v1/plugin-host/\n", "https://omc.example.com/api/v1/plugin-host" + wantRel},
		{"public_base_url: https://cpa.example.com" + resourcePrefix + "\n", "https://cpa.example.com" + wantRel},
	} {
		if err := configure([]byte(tc.cfg)); err != nil {
			t.Fatalf("configure(%q): %v", tc.cfg, err)
		}
		if got := qrPageURL("http://127.0.0.1:8317/v8/management/oauth/callback", nil, flowID); got != tc.want {
			t.Fatalf("qrPageURL with %q = %q, want %q", tc.cfg, got, tc.want)
		}
	}
}

func TestStaticLoginPluginPageIsPassiveAndHostSafe(t *testing.T) {
	resp, err := handleManagementResource(pluginapi.ManagementRequest{
		Method: http.MethodGet,
		Path:   resourcePrefix + "/login",
	})
	if err != nil {
		t.Fatalf("handleManagementResource(/login): %v", err)
	}
	if resp.StatusCode != http.StatusOK || resp.Headers.Get("Content-Type") != "text/html; charset=utf-8" {
		t.Fatalf("login page status=%d type=%q", resp.StatusCode, resp.Headers.Get("Content-Type"))
	}
	body := string(resp.Body)
	for _, mustContain := range []string{
		"./doubaowork.png",
		"./qr-image?flow=",
		"./qr-status?flow=",
		"../../../../v8/management/oauth/auth-url?provider=doubaowork",
		"../../../../v8/management/oauth/status",
		"../../../../v0/management/doubaowork-auth-url",
		"../../../../v0/management/get-auth-status",
	} {
		if !strings.Contains(body, mustContain) {
			t.Fatalf("login page missing %q", mustContain)
		}
	}
	for _, forbidden := range []string{"127.0.0.1", "localhost", "location.pathname"} {
		if strings.Contains(body, forbidden) {
			t.Fatalf("login page must not contain %q", forbidden)
		}
	}

	nonGet, err := handleManagementResource(pluginapi.ManagementRequest{
		Method: http.MethodPost,
		Path:   resourcePrefix + "/login",
	})
	if err != nil || nonGet.StatusCode != http.StatusMethodNotAllowed || nonGet.Headers.Get("Allow") != http.MethodGet {
		t.Fatalf("POST /login = %d allow=%q err=%v", nonGet.StatusCode, nonGet.Headers.Get("Allow"), err)
	}
}
