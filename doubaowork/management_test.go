package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func testStore(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "private")
	if err := configure([]byte("state_dir: " + dir)); err != nil {
		t.Fatal(err)
	}
	clear := func() {
		accountsRuntime.Lock()
		accountsRuntime.byKey = map[string]accountObservation{}
		accountsRuntime.Unlock()
		clearModelCache()
	}
	clear()
	t.Cleanup(func() { stopWorker(); clear(); _ = configure(nil) })
	return dir
}
func testControl(t *testing.T, files map[string][]byte) control {
	return control{call: func(m string, v, res any) error {
		switch m {
		case "host.auth.list":
			out := []pluginapi.HostAuthFileEntry{{Name: "outside.json", AuthIndex: "other", Provider: "other"}}
			for k := range files {
				out = append(out, pluginapi.HostAuthFileEntry{AuthIndex: k, Provider: credentialProvider, Name: k})
			}
			raw, _ := json.Marshal(map[string]any{"files": out})
			return json.Unmarshal(raw, res)
		case "host.auth.get":
			k := v.(map[string]string)["auth_index"]
			if _, ok := files[k]; !ok {
				t.Fatal("foreign account read")
			}
			b, _ := json.Marshal(map[string]any{"name": k, "json": json.RawMessage(files[k])})
			return json.Unmarshal(b, res)
		case "host.auth.save":
			req := v.(map[string]any)
			files[req["name"].(string)] = req["json"].(json.RawMessage)
			return nil
		default:
			t.Fatalf("unexpected method %s", m)
			return nil
		}
	}}
}
func TestNoAccountMutationOrSecretsInPanel(t *testing.T) {
	dir := testStore(t)
	c := testCredential()
	raw, _ := json.Marshal(c)
	var kv map[string]any
	_ = json.Unmarshal(raw, &kv)
	kv["disabled"] = true
	kv["arbitrary"] = "keep"
	kv["proxy_url"] = "secret-via-proxy"
	old, _ := json.Marshal(kv)
	files := map[string][]byte{"legacy.json": old}
	ctl := testControl(t, files)
	p := parseAuth(pluginapi.AuthParseRequest{FileName: "legacy.json", RawJSON: old})
	if !p.Handled || !p.Auth.Disabled || p.Auth.ID != "legacy.json" || string(files["legacy.json"]) != string(old) {
		t.Fatal("legacy parse")
	}
	login, e := ctl.mergeLogin(authFor(c))
	if e != nil || !login.Disabled || login.FileName != "legacy.json" || login.Metadata["arbitrary"] != "keep" {
		t.Fatal("QR overwrite")
	}
	other := c
	other.UID = "synthetic-b"
	fresh, _ := json.Marshal(other)
	added, skipped, e := ctl.importNew([]json.RawMessage{raw, fresh, fresh})
	if e != nil || added != 1 || skipped != 2 || string(files["legacy.json"]) != string(old) || len(files) != 2 {
		t.Fatal("duplicate import")
	}
	if _, e := os.Stat(dir); !os.IsNotExist(e) {
		t.Fatal("unexpected state write")
	}
	r := ctl.manage(pluginapi.ManagementRequest{Method: "GET", Path: managementRoot + "snapshot"})
	if r.StatusCode != 200 || !strings.Contains(string(r.Body), "disabled") {
		t.Fatal("missing disabled flag")
	}
	for _, s := range []string{c.UID, c.Name, c.DeviceID, "sessionid", "sess-val-1", "proxy_url", "secret-via-proxy", "legacy.json", "synthetic-b"} {
		if strings.Contains(string(r.Body), s) {
			t.Fatal("credential leaked")
		}
	}
	if ctl.manage(pluginapi.ManagementRequest{Method: "GET", Path: resourcePrefix + "/snapshot"}).StatusCode != 404 {
		t.Fatal("public admin route")
	}
	r = ctl.manage(pluginapi.ManagementRequest{Method: "POST", Path: managementRoot + "status", Body: []byte(fmt.Sprintf(`{"ids":["%s"],"disabled":false}`, accountKey(c.UID)))})
	if r.StatusCode != 200 || disabledJSON(files["legacy.json"]) || !strings.Contains(string(files["legacy.json"]), `"arbitrary":"keep"`) {
		t.Fatal("explicit enable destroyed metadata")
	}
}
func TestAccountPreferences(t *testing.T) {
	dir := testStore(t)
	c := testCredential()
	other := c
	other.UID = "second-fixture"
	cred, _ := json.Marshal(c)
	second, _ := json.Marshal(other)
	var disabled map[string]any
	_ = json.Unmarshal(second, &disabled)
	disabled["disabled"] = true
	second, _ = json.Marshal(disabled)
	files := map[string][]byte{"one.json": cred, "two.json": second}
	ctl := testControl(t, files)
	post := func(status int, action string, ids []string, args map[string]string) {
		t.Helper()
		cmd := map[string]any{"ids": ids}
		for k, v := range args {
			cmd[k] = v
		}
		b, _ := json.Marshal(cmd)
		r := ctl.manage(pluginapi.ManagementRequest{Method: "POST", Path: managementRoot + action, Body: b})
		if r.StatusCode != status {
			t.Fatalf("%s: got %d, want %d", action, r.StatusCode, status)
		}
	}
	one, two := []string{accountKey(c.UID)}, []string{accountKey(other.UID)}
	name := map[string]string{"alias": "  团队 <A>  "}
	for _, invalid := range []string{strings.Repeat("名", 33), "a\nb", "a\u202eb"} {
		post(400, "rename", one, map[string]string{"alias": invalid})
	}
	post(400, "rename", one, nil)
	post(400, "rename", []string{one[0], two[0]}, name)
	post(404, "rename", []string{"absent"}, name)
	post(200, "rename", two, name)
	pref := map[string]string{"model": "doubao-auto", "effort": "high"}
	post(409, "effort", one, pref)
	storeList(c.UID, fallbackModels())
	post(400, "effort", one, map[string]string{"model": "doubao-auto", "effort": "max"})
	post(200, "effort", one, pref)
	if err := loadJournal(dir); err != nil {
		t.Fatal(err)
	}
	a, b := accountView(localAccount{c: c, raw: cred}), accountView(localAccount{c: other, raw: second})
	if a["alias"] != "" || b["label"] != "团队 <A>" || b["disabled"] != true || len(files) != 2 || string(files["one.json"]) != string(cred) || string(files["two.json"]) != string(second) {
		t.Fatal("alias changed credentials, leaked across accounts or failed to persist")
	}
	if a["models"].([]map[string]any)[0]["override"] != "high" || policySnapshot().effort(two[0], fallbackModels()[0]) != "" {
		t.Fatal("effort scope")
	}
	check := func(requested string, want int) {
		t.Helper()
		input := []byte(fmt.Sprintf(`{"store":true,"session_id":%q,"messages":[{"role":"user","content":"fixture"}],"reasoning_effort":%q}`, newUUID(), requested))
		plan, release, err := beginRequest(pluginapi.ExecutorRequest{StorageJSON: cred, Model: "doubao-auto", Payload: input, AuthID: "fixture", Metadata: map[string]any{pluginapi.CallerScopeMetadataKey: "scope"}}, nil)
		if release != nil {
			defer release()
		}
		if want == 0 && err != nil {
			return
		}
		if err != nil || want == 0 || plan.EffortLevel != want {
			t.Fatalf("effort %q: got %d, want %d (%v)", requested, plan.EffortLevel, want, err)
		}
		wire, err := plan.httpRequest()
		if err != nil || !strings.Contains(string(wire.Body), fmt.Sprintf(`"reasoning_effort":%d`, want)) || strings.Count(string(wire.Body), fmt.Sprintf(`"reasoning_effort":"%d"`, want)) != 2 || !strings.Contains(string(wire.Body), `"conversation_init_ext"`) || !strings.Contains(string(wire.Body), `"total_window_size":"256000"`) {
			t.Fatal("wrong work effort or window")
		}
	}
	check("", 5)
	check("low", 3)
	check("max", 0)
	updated := fallbackModels()
	delete(updated[0].Levels, "high")
	storeList(c.UID, updated)
	check("", 4)
	storeList(c.UID, fallbackModels())
	post(200, "effort", one, map[string]string{"model": "doubao-auto", "effort": ""})
	check("", 4)
	post(200, "rename", two, map[string]string{"alias": ""})
	if !strings.HasPrefix(accountView(localAccount{c: other, raw: second})["label"].(string), "Work · ") {
		t.Fatal("reset alias")
	}
	if err := configure([]byte("state_dir: " + dir + "\nread_only: true")); err != nil {
		t.Fatal(err)
	}
	post(403, "rename", one, name)
	post(403, "effort", one, pref)
}

const openLanding = `{"code":0,"data":{"chosen_type":3,"landing_cards":[{"title":"Daily","card_id":"one","card_code":"live","card_style":1,"campaign_group_code":"today-v7","buttons":[{"interaction_type":"2","button_id":"tap","content":"签到"}]}]}}`

func emptyLedger() pluginapi.HTTPResponse {
	return pluginapi.HTTPResponse{StatusCode: 200, Body: []byte(`{"code":0,"data":{"records":[],"has_more":false}}`)}
}

func TestCheckinReservationScheduleAndRestart(t *testing.T) {
	dir := testStore(t)
	c := testCredential()
	raw, _ := json.Marshal(c)
	a := localAccount{raw: raw, c: c}
	ctl := testControl(t, map[string][]byte{"check.json": raw})
	var sent atomic.Int32
	now := time.Now().In(shanghai).AddDate(0, 0, -2)
	now = time.Date(now.Year(), now.Month(), now.Day(), 9, 1, 0, 0, shanghai).UTC()
	clock := now
	nowFunc = func() time.Time { return clock }
	t.Cleanup(func() { nowFunc = time.Now })
	ctl.sender = fakeSender(func(req pluginapi.HTTPRequest) (pluginapi.HTTPResponse, error) {
		if strings.Contains(req.URL, recordsPath) {
			return emptyLedger(), nil
		}
		if strings.Contains(req.URL, landingPath) {
			return pluginapi.HTTPResponse{StatusCode: 200, Body: []byte(openLanding)}, nil
		}
		if !strings.Contains(req.URL, checkinPath) {
			return pluginapi.HTTPResponse{StatusCode: 200, Body: []byte(`{"code":0,"data":{}}`)}, nil
		}
		n := sent.Add(1)
		if n == 2 {
			return pluginapi.HTTPResponse{}, errors.New("unknown")
		}
		return pluginapi.HTTPResponse{StatusCode: 200, Body: []byte(`{"code":0,"data":{"checked_in":true}}`)}, nil
	})
	runDue(ctl, now, nil)
	if sent.Load() != 0 {
		t.Fatal("default auto check-in")
	}
	if err := updatePolicy(func(j *journal) bool { j.Settings.Auto = true; return true }); err != nil {
		t.Fatal(err)
	}
	runDue(ctl, now.Add(-time.Hour), nil)
	if sent.Load() != 0 {
		t.Fatal("wrong timezone")
	}
	runDue(ctl, now, nil)
	if sent.Load() != 1 {
		t.Fatal("missed scheduled call")
	}
	if err := loadJournal(dir); err != nil {
		t.Fatal(err)
	}
	if claim(a, ctl.sender, now) != "checked" || sent.Load() != 1 {
		t.Fatal("reissued after restart")
	}
	later := now.Add(24 * time.Hour)
	clock = later
	var wg sync.WaitGroup
	for range 10 {
		wg.Go(func() {
			if claim(a, ctl.sender, later) != "unverified" {
				t.Error("false success on ambiguous response")
			}
		})
	}
	wg.Wait()
	if sent.Load() != 2 {
		t.Fatal("overlapping calls")
	}
	if err := loadJournal(dir); err != nil {
		t.Fatal(err)
	}
	runDue(ctl, later, nil)
	if sent.Load() != 2 {
		t.Fatal("retried ambiguous action")
	}
	p := filepath.Join(dir, "policy.json")
	st, err := os.Stat(p)
	if err != nil || st.Mode().Perm() != 0600 {
		t.Fatal("insecure receipts")
	}
	b, _ := os.ReadFile(p)
	if strings.Contains(string(b), c.UID) || strings.Contains(string(b), "sessionid") {
		t.Fatal("leaked credential")
	}
	a.entry.Disabled = true
	if claim(a, ctl.sender, later.Add(24*time.Hour)) != "disabled" {
		t.Fatal("disabled account checked in")
	}
}
func TestNoFalseCheckinSuccess(t *testing.T) {
	testStore(t)
	for i, tc := range []struct {
		status       int
		body, expect string
	}{{200, `{"code":0,"data":{"idempotent":true}}`, "already"}, {200, `{"data":{"checked_in":true}}`, "unverified"}, {500, `{"code":0,"data":{"checked_in":true}}`, "unverified"}, {200, `{"code":710010702}`, "unverified"}, {200, `{"code":0,"msg":"已签到"}`, "unverified"}} {
		c := testCredential()
		c.UID = fmt.Sprint("check-", i)
		b, _ := json.Marshal(c)
		got := claim(localAccount{raw: b, c: c}, fakeSender(func(req pluginapi.HTTPRequest) (pluginapi.HTTPResponse, error) {
			if strings.Contains(req.URL, recordsPath) {
				return emptyLedger(), nil
			}
			if strings.Contains(req.URL, landingPath) {
				return pluginapi.HTTPResponse{StatusCode: 200, Body: []byte(openLanding)}, nil
			}
			return pluginapi.HTTPResponse{StatusCode: tc.status, Body: []byte(tc.body)}, nil
		}), time.Now())
		if got != tc.expect {
			t.Fatalf("%d: %s", i, got)
		}
	}
}
func TestActivityBeforeClaim(t *testing.T) {
	testStore(t)
	c := testCredential()
	raw, _ := json.Marshal(c)
	a := localAccount{raw: raw, c: c}
	now := time.Now()
	if err := updatePolicy(func(j *journal) bool {
		j.Checkins[a.key()] = checkinRecord{Date: workDate(now), Result: "no_campaign"}
		j.Settings.Auto = true
		j.Settings.Hour = 0
		return true
	}); err != nil {
		t.Fatal(err)
	}
	landing := `{"code":0,"data":{"chosen_type":0}}`
	reads, sent := 0, 0
	sender := fakeSender(func(r pluginapi.HTTPRequest) (pluginapi.HTTPResponse, error) {
		if strings.Contains(r.URL, recordsPath) {
			return emptyLedger(), nil
		}
		if strings.Contains(r.URL, reportPath) {
			t.Fatal("unexpected startup")
		}
		if strings.Contains(r.URL, landingPath) {
			reads++
			if string(r.Body) != "{}" {
				t.Fatal("injected trigger")
			}
			return pluginapi.HTTPResponse{StatusCode: 200, Body: []byte(landing)}, nil
		}
		if strings.Contains(r.URL, checkinPath) {
			sent++
			if string(r.Body) != `{"scene":"today-v7"}` {
				t.Fatal("stale activity")
			}
		}
		return pluginapi.HTTPResponse{StatusCode: 200, Body: []byte(`{"code":"200","data":{"checked_in":true,"reward_status":"4"}}`)}, nil
	})
	ctl := testControl(t, map[string][]byte{"sample.json": raw})
	ctl.sender = sender
	runDue(ctl, now, nil)
	if reads != 0 {
		t.Fatal("automatic replay of legacy absence")
	}
	if s, _ := readActivity(a, sender, now); s != "startup_ready" || sent != 0 {
		t.Fatal("wrong activity")
	}
	landing = openLanding
	if s, _ := readActivity(a, sender, now); s != "available" || sent != 0 {
		t.Fatal("check must not claim")
	}
	for range 2 {
		if claim(a, sender, now) != "reward_failed" || sent != 1 {
			t.Fatal("replayed failed reward or did not recover")
		}
	}
	for input, want := range map[string]string{
		`{"code":"0","data":{"chosen_type":"1","main_page_info":{"title":"Daily","buttons":[{"button_type":2,"content":"go"}]}}}`:       "available",
		`{"code":0,"data":{"chosen_type":2,"complete_page_info":{"title":"Done"}}}`:                                                     "already",
		`{"code":0,"data":{"chosen_type":3,"landing_cards":[{"card_id":"1","title":"Done","card_code":"auto_checkin","CardStyle":2}]}}`: "already",
		strings.Replace(openLanding, `"interaction_type":"2"`, `"interaction_type":1`, 1):                                               "no_campaign",
		strings.Replace(openLanding, `"content":"签到"`, `"content":" "`, 1):                                                              "activity_unknown",
		strings.Replace(openLanding, `"button_id":"tap"`, `"button_id":""`, 1):                                                          "activity_unknown",
		strings.Replace(openLanding, `"interaction_type":"2"`, `"interaction_type":2,"disabled":true`, 1):                               "no_campaign",
		strings.Replace(openLanding, `"chosen_type":3`, `"chosen_type":3,"need_retry":true`, 1):                                         "activity_unknown",
		strings.Replace(openLanding, "today-v7", "https://invalid", 1):                                                                  "activity_unknown",
		`{"code":0,"data":{}}`: "activity_unknown",
	} {
		if got, scene := parseActivity([]byte(input)); got != want || scene != "" {
			t.Fatalf("%s %s %s", input, got, scene)
		}
	}
	a.c.InstallID = ""
	if s, _ := readActivity(a, sender, now); s != "client_required" || reads != 3 {
		t.Fatal("login type")
	}
}
func TestPanelMonthlyUsage(t *testing.T) {
	testStore(t)
	c := testCredential()
	raw, _ := json.Marshal(c)
	ctl := testControl(t, map[string][]byte{"example.json": raw})
	snapshot := func() *monthlyUsage {
		r := ctl.manage(pluginapi.ManagementRequest{Method: "GET", Path: managementRoot + "snapshot"})
		var s struct {
			Accounts []struct{ Usage accountObservation }
		}
		if r.StatusCode != 200 || json.Unmarshal(r.Body, &s) != nil || len(s.Accounts) != 1 {
			t.Fatal("invalid panel snapshot")
		}
		return s.Accounts[0].Usage.Monthly
	}
	window := doubaoWindowLimit{
		UsedAmount: json.RawMessage(`250.25`), TotalAmount: json.RawMessage(`"1,000"`),
		StartTime: json.RawMessage(`1000`), EndTime: json.RawMessage(`4102444800000`),
	}
	section := &doubaoLimitSection{WindowLimitGroups: []doubaoLimitGroup{
		{FeatureGroup: "monthly_quota", WindowLimits: []doubaoWindowLimit{window}},
	}}
	record := func(s doubaoQuotaSummaryData) *monthlyUsage {
		observeBalance(c.UID, normalizeDoubaoQuota(s, doubaoQuotaOverviewData{}, nil), s)
		return snapshot()
	}
	m := record(doubaoQuotaSummaryData{
		WindowLimitSection: section, IncentiveQuotaSection: section, EnterpriseWindowLimitSection: section,
	})
	if m == nil || m.Used != 250.25 || m.Total != 1000 || m.Start != "1970-01-01T00:16:40Z" || m.End != "2100-01-01T00:00:00Z" {
		t.Fatalf("wrong monthly window: %+v", m)
	}
	if record(doubaoQuotaSummaryData{IncentiveQuotaSection: section}) != nil {
		t.Fatal("old or bonus window counted as monthly")
	}
	expired, future, over := window, window, window
	expired.EndTime = window.StartTime
	future.StartTime = window.EndTime
	over.UsedAmount = json.RawMessage(`1001`)
	for name, windows := range map[string][]doubaoWindowLimit{
		"duplicate": {window, window}, "percentage": {{UsedPercent: json.RawMessage(`20`)}},
		"expired": {expired}, "future": {future}, "over limit": {over},
	} {
		section.WindowLimitGroups[0].WindowLimits = windows
		if record(doubaoQuotaSummaryData{WindowLimitSection: section}) != nil {
			t.Fatalf("%s window counted", name)
		}
	}
	section.WindowLimitGroups[0].WindowLimits = []doubaoWindowLimit{expired, window, future}
	if active := record(doubaoQuotaSummaryData{WindowLimitSection: section}); active == nil || *active != *m {
		t.Fatal("failed to select the only active window")
	}
}

func TestQuotaPauseRecoveryPerAccount(t *testing.T) {
	dir := testStore(t)
	a, b := testCredential(), testCredential()
	b.UID = "other"
	q := pluginapi.QuotaFetchResponse{}
	observeBalance(a.UID, q, doubaoQuotaSummaryData{QuotaRemainingAmount: json.RawMessage(`"0"`)})
	if guardQuota(a) == nil || guardQuota(b) != nil {
		t.Fatal("quota not isolated")
	}
	if loadJournal(dir) != nil || !policySnapshot().Paused[accountKey(a.UID)] {
		t.Fatal("pause not persisted")
	}
	observeBalance(a.UID, q, doubaoQuotaSummaryData{})
	if guardQuota(a) == nil {
		t.Fatal("unknown was counted as recovery")
	}
	if len(normalizeDoubaoQuota(doubaoQuotaSummaryData{}, doubaoQuotaOverviewData{}, nil).Groups) > 0 {
		t.Fatal("invented zero balance")
	}
	observeBalance(a.UID, q, doubaoQuotaSummaryData{QuotaRemainingAmount: json.RawMessage(`"7"`)})
	if guardQuota(a) != nil || policySnapshot().Paused[accountKey(a.UID)] {
		t.Fatal("not recovered")
	}
}
func TestCatalogIsolationStaleAndOrder(t *testing.T) {
	dir := testStore(t)
	a, b := testCredential(), testCredential()
	b.UID = "other"
	seeds := fallbackModels()
	storeList(a.UID, seeds)
	sender := fakeSender(func(pluginapi.HTTPRequest) (pluginapi.HTTPResponse, error) {
		return pluginapi.HTTPResponse{StatusCode: 503}, nil
	})
	if len(fetchModels(sender, b)) > 0 {
		t.Fatal("borrowed catalog")
	}
	list, _ := reloadModels(sender, a)
	if len(list) != len(seeds) || !modelCache[a.UID].stale {
		t.Fatal("missing stale catalog")
	}
	if updatePolicy(func(j *journal) bool {
		j.Settings.Order = []string{seeds[3].ID}
		j.Settings.Hidden = []string{seeds[0].ID}
		return true
	}) != nil || loadJournal(dir) != nil {
		t.Fatal("cannot persist settings")
	}
	storeList(a.UID, seeds)
	list = fetchModels(sender, a)
	if list[0].ID != seeds[3].ID || len(list) != len(seeds)-1 {
		t.Fatal("bad sort or visibility")
	}
	denied := fakeSender(func(pluginapi.HTTPRequest) (pluginapi.HTTPResponse, error) {
		return pluginapi.HTTPResponse{StatusCode: 403}, nil
	})
	if m, _ := reloadModels(denied, a); len(m) != 0 {
		t.Fatal("served stale after access revoked")
	}
	if len(fetchModels(sender, a)) != 0 {
		t.Fatal("revocation cleared by transport failure")
	}
}
func TestResourceAndReadOnlyGuards(t *testing.T) {
	dir := testStore(t)
	if err := configure([]byte("state_dir: " + dir + "\nread_only: true")); err != nil {
		t.Fatal(err)
	}
	r, err := handleManagementResource(pluginapi.ManagementRequest{Method: "GET", Path: resourcePrefix + "/panel"})
	if err != nil || r.StatusCode != 200 || !strings.Contains(r.Headers.Get("Content-Security-Policy"), "connect-src 'self'") {
		t.Fatal("panel resource")
	}
	for _, name := range []string{"localStorage", "sessionStorage", "innerHTML", "https://", "cli-proxy-auth"} {
		if strings.Contains(string(r.Body), name) {
			t.Fatal("unsafe frontend")
		}
	}
	for _, action := range []string{"status", "import", "settings", "checkin"} {
		if (control{}).manage(pluginapi.ManagementRequest{Path: managementRoot + action, Method: "POST", Body: []byte(`{}`)}).StatusCode != 403 {
			t.Fatal("read-only write allowed")
		}
	}
	for _, action := range []string{"auth.refresh", "auth.login.start", "auth.login.poll"} {
		if _, err := handleMethod(action, nil); statusOf(err) != 403 {
			t.Fatal("read-only upstream mutation allowed")
		}
	}
}
