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

var shanghai = time.FixedZone("Asia/Shanghai", 8*60*60)

func workDate(now time.Time) string { return now.In(shanghai).Format("2006-01-02") }

type activityView struct {
	Status string    `json:"status"`
	At     time.Time `json:"at"`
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
		return "no_campaign", ""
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

func rememberActivity(a localAccount, now time.Time, status string) {
	accountsRuntime.Lock()
	defer accountsRuntime.Unlock()
	k := a.key()
	o := accountsRuntime.byKey[k]
	if !o.Activity.At.After(now) {
		o.Activity = activityView{status, now}
		accountsRuntime.byKey[k] = o
	}
}

func readActivity(a localAccount, sender httpSender, now time.Time) (status, scene string) {
	defer func() { rememberActivity(a, now, status) }()
	if reason := activityEligibility(a, now); reason != "" {
		return reason, ""
	}
	// No cold-start, badge, report or task-trigger parameters on a panel read.
	req := campaignRequest(a, now, landingPath, []byte(`{}`))
	if req.Headers.Get("Cookie") == "" {
		return "reauth_required", ""
	}
	resp, err := sender.Do(req)
	if err != nil {
		return "activity_unknown", ""
	}
	f := classifyUpstream(resp.StatusCode, resp.Headers, resp.Body)
	if f.Status == 401 || f.Status == 403 || f.Status == 429 {
		observeError(a.c.UID, f.Status)
		return f.Code, ""
	}
	if resp.StatusCode != 200 {
		return "activity_unknown", ""
	}
	return parseActivity(resp.Body)
}

func (r checkinRecord) blocks(date string) bool {
	return r.Date > date || r.Date == date && r.Result != "no_campaign"
}

func claim(a localAccount, sender httpSender, now time.Time) string {
	return claimActivity(a, sender, now, false)
}

var claiming sync.Map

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
	status, scene := readActivity(a, sender, now)
	if status != "available" && status != "already" {
		return status
	}
	if getConfig().ReadOnly {
		return "disabled"
	}
	if reason := activityEligibility(a, now); reason != "" {
		return reason
	}
	// The currently selected landing action can legitimately have no scene.
	body, _ := json.Marshal(struct {
		Scene string `json:"scene,omitempty"`
	}{scene})
	req := campaignRequest(a, now, checkinPath, body)
	if req.Headers.Get("Cookie") == "" {
		return "reauth_required"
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
			j.Checkins[k] = checkinRecord{date, result}
			return true
		}
		j.Checkins[k] = checkinRecord{date, result}
		send = true
		return true
	})
	if err != nil {
		return "state_unavailable"
	}
	if !send {
		return result
	}
	resp, err := sender.Do(req)
	var r struct {
		Code  json.Number `json:"code"`
		Error int         `json:"error_code"`
		Data  struct {
			Checked bool        `json:"checked_in"`
			Already bool        `json:"idempotent"`
			Reward  json.Number `json:"reward_status"`
		} `json:"data"`
	}
	if err == nil {
		f := classifyUpstream(resp.StatusCode, resp.Headers, resp.Body)
		if f.Status == 401 || f.Status == 403 || f.Status == 429 {
			observeError(a.c.UID, f.Status)
			result = f.Code
		} else if resp.StatusCode == 200 && json.Unmarshal(resp.Body, &r) == nil && r.Error == 0 {
			switch {
			case r.Code == "710010702":
				result = "no_campaign"
			case r.Code != "0" && r.Code != "200":
			case r.Data.Checked && r.Data.Reward == "4":
				result = "reward_failed"
			case r.Data.Already:
				result = "already"
			case r.Data.Checked:
				result = "checked"
			}
		}
	}
	rememberActivity(a, now, result)
	if result == "unverified" || result == "checked" || result == "already" {
		_, _ = quotaFetch(pluginapi.QuotaFetchRequest{StorageJSON: a.raw}, sender)
	}
	if result == "unverified" {
		return result
	}
	if updatePolicy(func(j *journal) bool {
		if j.Checkins[k].Date != date {
			return false
		}
		j.Checkins[k] = checkinRecord{date, result}
		return true
	}) != nil {
		return "unverified"
	}
	return result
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
		// An empty landing is not a receipt. Limit background rechecks, not the manual button.
		last := observation(a.c.UID).Activity
		if last.Status != "available" && last.Status != "already" && workDate(last.At) == workDate(now) && now.Sub(last.At) < 30*time.Minute {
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
