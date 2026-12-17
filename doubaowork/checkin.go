package main

import (
	"encoding/json"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

const checkinPath = "/alice/ug/campaign/landing/checkin"
const landingPath = "/alice/ug/campaign/landing/get"
const reportPath = "/alice/ug/campaign/landing/report"
const recordsPath = "/alice/ug/campaign/quota/records/"

var shanghai = time.FixedZone("Asia/Shanghai", 8*60*60)

func workDate(now time.Time) string { return now.In(shanghai).Format("2006-01-02") }

type activityView struct {
	Status string    `json:"status"`
	At     time.Time `json:"at"`
	Points int64     `json:"points,omitempty"`
}

// Only consume explicit check-in actions or receipts, never display text,
// links, quota balances, or one of the alternative pages in the response.
type landingButton struct {
	ID          string      `json:"button_id"`
	Content     string      `json:"content"`
	Interaction json.Number `json:"interaction_type"`
	Type        json.Number `json:"button_type"`
	Disabled    bool        `json:"disabled"`
	Enabled     *bool       `json:"enabled"`
}
type landingCard struct {
	ID       string          `json:"card_id"`
	Title    string          `json:"title"`
	Code     string          `json:"card_code"`
	Style    json.Number     `json:"card_style"`
	AltStyle json.Number     `json:"CardStyle"`
	Group    string          `json:"campaign_group_code"`
	Buttons  []landingButton `json:"buttons"`
}

var campaignCode = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,128}$`)

func parseActivity(raw []byte) (string, string) {
	var env struct {
		Code  json.Number `json:"code"`
		Error int         `json:"error_code"`
		Data  struct {
			Retry    bool        `json:"need_retry"`
			Chosen   json.Number `json:"chosen_type"`
			Group    string      `json:"campaign_group_code"`
			Main     landingCard `json:"main_page_info"`
			Complete *struct {
				Title string `json:"title"`
			} `json:"complete_page_info"`
			Cards []landingCard `json:"landing_cards"`
		} `json:"data"`
	}
	if json.Unmarshal(raw, &env) != nil || env.Error != 0 {
		return "activity_unknown", ""
	}
	if env.Code == "710010702" {
		return "no_campaign", ""
	}
	d := env.Data
	if (env.Code != "0" && env.Code != "200") || d.Retry {
		return "activity_unknown", ""
	}
	cards := d.Cards
	switch d.Chosen {
	case "0":
		// Empty passive landing, unlike an explicit rejection or disabled button.
		return "startup_ready", ""
	case "1":
		cards = []landingCard{d.Main}
	case "2":
		if d.Complete != nil && d.Complete.Title != "" {
			return "already", ""
		}
		return "activity_unknown", ""
	case "3":
		if cards == nil {
			return "activity_unknown", ""
		}
	default:
		return "activity_unknown", ""
	}
	var found bool
	var scene string
	for _, card := range cards {
		if strings.TrimSpace(card.Title) == "" {
			return "activity_unknown", ""
		}
		if d.Chosen == "3" {
			if card.ID == "" || card.Code == "" || card.Style != "" && card.AltStyle != "" && card.Style != card.AltStyle {
				return "activity_unknown", ""
			}
			style := firstNonEmpty(string(card.AltStyle), string(card.Style))
			if len(cards) == 1 && card.Code == "auto_checkin" && style == "2" {
				return "already", ""
			}
			if style != "1" {
				return "activity_unknown", ""
			}
		}
		buttonIDs := make(map[string]bool)
		for _, b := range card.Buttons {
			if d.Chosen == "3" {
				id := strings.TrimSpace(b.ID)
				if id == "" || buttonIDs[id] || strings.TrimSpace(b.Content) == "" {
					return "activity_unknown", ""
				}
				buttonIDs[id] = true
			}
			if b.Disabled || b.Enabled != nil && !*b.Enabled {
				continue
			}
			if d.Chosen == "1" && b.Type != "2" || d.Chosen == "3" && b.Interaction != "2" {
				continue
			}
			if strings.TrimSpace(b.Content) == "" {
				return "activity_unknown", ""
			}
			group := firstNonEmpty(card.Group, d.Group)
			if found && scene != group || group != "" && !campaignCode.MatchString(group) {
				return "activity_unknown", ""
			}
			found, scene = true, group
		}
	}
	if found {
		return "available", scene
	}
	return "no_campaign", ""
}

func campaignRequest(a localAccount, now time.Time, path string, body []byte) pluginapi.HTTPRequest {
	endpoint := webHost + path + "?" + a.c.cliQueryParams().Encode()
	headers := a.c.cliHeaders(endpoint, map[string]string{"Content-Type": "application/json"}, now)
	if token := a.c.csrfToken(); token != "" {
		headers.Set("X-Tt-Passport-Csrf-Token", token)
	}
	return pluginapi.HTTPRequest{Method: "POST", URL: endpoint, Headers: headers, Body: body}
}

func activityEligibility(a localAccount, now time.Time) string {
	if a.disabled() || a.entry.Unavailable {
		return "disabled"
	}
	if exp := a.c.sessionExpiry(); !exp.IsZero() && !now.Before(exp) {
		return "reauth_required"
	}
	var meta struct {
		App json.RawMessage `json:"local_app_id"`
	}
	_ = json.Unmarshal(a.raw, &meta)
	if rawIDString(meta.App) == webAID || a.c.InstallID == "" {
		return "client_required"
	}
	if state := observation(a.c.UID); state.Status == "reauth_required" || state.Status == "verification_required" || now.Before(state.Cooldown) {
		return state.Status
	}
	return ""
}

func rememberActivity(a localAccount, now time.Time, status string, points int64) {
	accountsRuntime.Lock()
	defer accountsRuntime.Unlock()
	k := a.key()
	o := accountsRuntime.byKey[k]
	if !o.Activity.At.After(now) {
		o.Activity = activityView{Status: status, At: now, Points: points}
		accountsRuntime.byKey[k] = o
	}
}

func campaignCall(a localAccount, sender httpSender, now time.Time, path, body string) ([]byte, string) {
	if reason := activityEligibility(a, now); reason != "" {
		return nil, reason
	}
	req := campaignRequest(a, now, path, []byte(body))
	if req.Headers.Get("Cookie") == "" {
		return nil, "reauth_required"
	}
	resp, err := sender.Do(req)
	if err != nil {
		return nil, "activity_unknown"
	}
	f := classifyUpstream(resp.StatusCode, resp.Headers, resp.Body)
	if f.Status == 401 || f.Status == 403 || f.Status == 429 {
		observeError(a.c.UID, f.Status)
		return nil, f.Code
	}
	if resp.StatusCode != 200 {
		return nil, "activity_unknown"
	}
	return resp.Body, ""
}

type campaignReply struct {
	Code  json.Number `json:"code"`
	Error int         `json:"error_code"`
}

func (r campaignReply) ok() bool { return r.Error == 0 && (r.Code == "0" || r.Code == "200") }

// The signed-in desktop may have received the reward without leaving a landing card.
func dailyReward(a localAccount, sender httpSender, now time.Time) (int64, string) {
	raw, failure := campaignCall(a, sender, now, recordsPath, `{"page_size":20,"source_platforms":["pc"]}`)
	if failure != "" {
		return 0, failure
	}
	var r struct {
		campaignReply
		Data struct {
			More    bool `json:"has_more"`
			Records []struct {
				Task     string      `json:"task_code"`
				Platform string      `json:"source_platform"`
				Unit     string      `json:"unit"`
				Amount   json.Number `json:"amount"`
				At       json.Number `json:"create_time_ms"`
			} `json:"records"`
		} `json:"data"`
	}
	if json.Unmarshal(raw, &r) != nil || !r.ok() || r.Data.Records == nil {
		return 0, "activity_unknown"
	}
	today := workDate(now)
	covered := !r.Data.More
	for _, x := range r.Data.Records {
		ms, err := x.At.Int64()
		if err != nil || ms < 1e12 {
			return 0, "activity_unknown"
		}
		day := workDate(time.UnixMilli(ms))
		covered = covered || day < today
		if day == today && x.Task == "daily_signin" && x.Platform == "pc" && x.Unit == "POINT" {
			points, err := x.Amount.Int64()
			if err != nil || points <= 0 {
				return 0, "activity_unknown"
			}
			return points, ""
		}
	}
	// A partial day in the newest-first ledger is not proof of absence.
	if !covered {
		return 0, "activity_unknown"
	}
	return 0, ""
}

func readActivity(a localAccount, sender httpSender, now time.Time) (status, scene string) {
	status, scene, points := inspectActivity(a, sender, now)
	rememberActivity(a, now, status, points)
	return status, scene
}

func inspectActivity(a localAccount, sender httpSender, now time.Time) (string, string, int64) {
	points, failure := dailyReward(a, sender, now)
	if failure != "" {
		return failure, "", 0
	}
	if points > 0 {
		return "already", "", points
	}
	if old := policySnapshot().Checkins[a.key()]; old.blocks(workDate(now)) {
		return old.Result, "", old.Points
	}
	// Plain reads must never cause a desktop startup or claim.
	raw, failure := campaignCall(a, sender, now, landingPath, `{}`)
	if failure != "" {
		return failure, "", 0
	}
	status, scene := parseActivity(raw)
	return status, scene, 0
}

func (r checkinRecord) blocks(date string) bool {
	return r.Date > date || r.Date == date && r.Result != "no_campaign"
}

func claim(a localAccount, sender httpSender, now time.Time) string {
	return claimActivity(a, sender, now, false)
}

var claiming sync.Map

// Called only after reserving the day's attempt. A startup itself may pay out.
func startLanding(a localAccount, sender httpSender, now time.Time) (string, string) {
	raw, failure := campaignCall(a, sender, now, reportPath, `{"event_type":"cold_start","biz_event_name":"cold_start"}`)
	if failure != "" {
		return failure, ""
	}
	var report campaignReply
	if json.Unmarshal(raw, &report) != nil || !report.ok() {
		return "activity_unknown", ""
	}
	for _, wait := range []time.Duration{0, 500 * time.Millisecond, time.Second} {
		time.Sleep(wait)
		if getConfig().ReadOnly || workDate(nowFunc()) != workDate(now) {
			return "unverified", ""
		}
		raw, failure = campaignCall(a, sender, now, landingPath, `{"scene":"cold_start"}`)
		if failure != "" {
			return failure, ""
		}
		var r struct {
			campaignReply
			Data struct {
				Retry bool `json:"need_retry"`
			} `json:"data"`
		}
		if json.Unmarshal(raw, &r) != nil || !r.ok() || !r.Data.Retry {
			return parseActivity(raw)
		}
	}
	return "activity_unknown", ""
}

func claimActivity(a localAccount, sender httpSender, now time.Time, automatic bool) string {
	if getConfig().ReadOnly || a.disabled() {
		return "disabled"
	}
	k, date := a.key(), workDate(now)
	if _, busy := claiming.LoadOrStore(k, struct{}{}); busy {
		return "unverified"
	}
	defer claiming.Delete(k)
	if old := policySnapshot().Checkins[k]; old.blocks(date) || automatic && old.Date == date {
		return old.Result
	}
	status, scene, points := inspectActivity(a, sender, now)
	if status != "available" && status != "already" && status != "startup_ready" {
		rememberActivity(a, now, status, 0)
		return status
	}
	if getConfig().ReadOnly || workDate(nowFunc()) != date {
		return "disabled"
	}
	result := "unverified"
	send := false
	// Write an intent *before* sending, so crashes and ambiguous timeouts are
	// never replayed. A quota read does not prove the reward was received.
	err := updatePolicy(func(j *journal) bool {
		if automatic && (!j.Settings.Auto || now.In(shanghai).Hour() < j.Settings.Hour) {
			result = "disabled"
			return false
		}
		if old := j.Checkins[k]; old.blocks(date) || automatic && old.Date == date {
			result = old.Result
			return false
		}
		if status == "already" {
			result = "already"
		} else {
			send = true
		}
		j.Checkins[k] = checkinRecord{Date: date, Result: result, Points: points}
		return true
	})
	if err != nil {
		return "state_unavailable"
	}
	if !send {
		rememberActivity(a, now, result, points)
		return result
	}
	result, points = finishCheckin(a, sender, now, automatic, status, scene)
	rememberActivity(a, now, result, points)
	if (result == "checked" || result == "already") && activityEligibility(a, now) == "" {
		_, _ = quotaFetch(pluginapi.QuotaFetchRequest{StorageJSON: a.raw}, sender)
	}
	if result == "unverified" {
		return result
	}
	if updatePolicy(func(j *journal) bool {
		if j.Checkins[k].Date != date {
			return false
		}
		j.Checkins[k] = checkinRecord{Date: date, Result: result, Points: points}
		return true
	}) != nil {
		return "unverified"
	}
	return result
}

func finishCheckin(a localAccount, sender httpSender, now time.Time, automatic bool, status, scene string) (string, int64) {
	if status == "startup_ready" {
		status, scene = startLanding(a, sender, now)
		switch status {
		case "available", "already", "no_campaign", "startup_ready", "activity_unknown":
		default:
			return status, 0
		}
		// Startup can award points even when the response has no card or a stale button.
		points, failure := dailyReward(a, sender, now)
		if points > 0 || status == "already" {
			return "already", points
		}
		if failure != "" || status != "available" {
			return "unverified", 0
		}
	}
	prefs := policySnapshot().Settings
	if getConfig().ReadOnly || workDate(nowFunc()) != workDate(now) || automatic && (!prefs.Auto || now.In(shanghai).Hour() < prefs.Hour) {
		return "unverified", 0
	}
	result := submitCheckin(a, sender, now, scene)
	if result != "unverified" && result != "checked" && result != "already" {
		return result, 0
	}
	points, _ := dailyReward(a, sender, now)
	if points > 0 && result == "unverified" {
		result = "already"
	}
	return result, points
}

func submitCheckin(a localAccount, sender httpSender, now time.Time, scene string) string {
	body, _ := json.Marshal(struct {
		Scene string `json:"scene,omitempty"`
	}{scene})
	raw, failure := campaignCall(a, sender, now, checkinPath, string(body))
	if failure != "" && failure != "activity_unknown" {
		return failure
	}
	var r struct {
		campaignReply
		Data struct {
			Checked bool        `json:"checked_in"`
			Already bool        `json:"idempotent"`
			Reward  json.Number `json:"reward_status"`
		} `json:"data"`
	}
	if json.Unmarshal(raw, &r) != nil || !r.ok() {
		return "unverified"
	}
	switch {
	case r.Data.Checked && r.Data.Reward == "4":
		return "reward_failed"
	case r.Data.Already:
		return "already"
	case r.Data.Checked:
		return "checked"
	}
	return "unverified"
}

var timerState struct {
	sync.Mutex
	stop chan struct{}
	done chan struct{}
}

func stopWorker() {
	timerState.Lock()
	defer timerState.Unlock()
	if timerState.stop != nil {
		close(timerState.stop)
		<-timerState.done
		timerState.stop, timerState.done = nil, nil
	}
}
func runDue(ctl control, now time.Time, stop <-chan struct{}) {
	p := policySnapshot()
	if !p.Settings.Auto || getConfig().ReadOnly || now.In(shanghai).Hour() < p.Settings.Hour {
		return
	}
	accounts, err := ctl.accounts()
	if err != nil {
		return
	}
	for _, a := range accounts {
		select {
		case <-stop:
			return
		default:
		}
		if !policySnapshot().Settings.Auto {
			return
		}
		if a.entry.Unavailable || a.disabled() || p.Checkins[a.key()].Date >= workDate(now) {
			continue
		}
		// A passive empty landing must not postpone the scheduled startup.
		last := observation(a.c.UID).Activity
		if last.Status != "available" && last.Status != "already" && last.Status != "startup_ready" && workDate(last.At) == workDate(now) && now.Sub(last.At) < 30*time.Minute {
			continue
		}
		claimActivity(a, ctl.sender, now, true)
	}
}
func startWorker() {
	if getConfig().ReadOnly {
		return
	}
	timerState.Lock()
	defer timerState.Unlock()
	if timerState.stop != nil {
		return
	}
	stop := make(chan struct{})
	done := make(chan struct{})
	timerState.stop, timerState.done = stop, done
	go func() {
		defer close(done)
		ticker := time.NewTicker(time.Minute)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case now := <-ticker.C:
				expireConversations(now)
				reapNativeSessions(now)
				runDue(hostControl(""), now, stop)
			}
		}
	}()
}
