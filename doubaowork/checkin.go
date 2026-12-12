package main

import (
	"encoding/json"
	"sync"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

const checkinPath = "/alice/ug/campaign/landing/checkin"

var shanghai = time.FixedZone("Asia/Shanghai", 8*60*60)

func workDate(now time.Time) string { return now.In(shanghai).Format("2006-01-02") }
func claim(a localAccount, sender httpSender, now time.Time) string {
	if a.disabled() || getConfig().ReadOnly {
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
		return "no_campaign"
	}
	if state := observation(a.c.UID); state.Status == "reauth_required" || state.Status == "verification_required" || now.Before(state.Cooldown) {
		return state.Status
	}
	k, date := a.key(), workDate(now)
	result := "unverified"
	send := false
	// Write an intent *before* sending, so crashes and ambiguous timeouts are
	// never replayed. A quota read does not prove the reward was received.
	err := updatePolicy(func(j *journal) bool {
		if old := j.Checkins[k]; old.Date >= date {
			result = old.Result
			return false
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
	endpoint := webHost + checkinPath + "?" + a.c.cliQueryParams().Encode()
	headers := a.c.cliHeaders(endpoint, map[string]string{"Content-Type": "application/json"}, now)
	if token := a.c.csrfToken(); token != "" {
		headers.Set("X-Tt-Passport-Csrf-Token", token)
	}
	if headers.Get("Cookie") == "" {
		return "reauth_required"
	}
	resp, err := sender.Do(pluginapi.HTTPRequest{Method: "POST", URL: endpoint, Headers: headers, Body: []byte(`{"scene":"pc_incentive_task_mvp_v3","biz_params":{}}`)})
	var r struct {
		Code *int `json:"code"`
		Data struct {
			Checked bool `json:"checked_in"`
			Already bool `json:"idempotent"`
		} `json:"data"`
	}
	if err == nil {
		f := classifyUpstream(resp.StatusCode, resp.Headers, resp.Body)
		if f.Status == 401 || f.Status == 403 || f.Status == 429 {
			observeError(a.c.UID, f.Status)
			result = f.Code
		} else if resp.StatusCode == 200 && json.Unmarshal(resp.Body, &r) == nil && r.Code != nil {
			switch {
			case *r.Code == 710010702:
				result = "no_campaign"
			case *r.Code == 0 && r.Data.Already:
				result = "already"
			case *r.Code == 0 && r.Data.Checked:
				result = "checked"
			}
		}
	}
	if result == "unverified" {
		_, _ = quotaFetch(pluginapi.QuotaFetchRequest{StorageJSON: a.raw}, sender)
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
		claim(a, ctl.sender, now)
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
				runDue(hostControl(""), now, stop)
			}
		}
	}()
}
