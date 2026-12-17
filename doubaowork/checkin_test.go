package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func rewardLedger(at time.Time) pluginapi.HTTPResponse {
	return pluginapi.HTTPResponse{StatusCode: 200, Body: []byte(fmt.Sprintf(`{"code":0,"data":{"has_more":true,"records":[{"task_code":"daily_signin","source_platform":"pc","amount":"200","unit":"POINT","create_time_ms":%d}]}}`, at.UnixMilli()))}
}

func TestDesktopStartup(t *testing.T) {
	for _, tc := range []struct {
		name, want       string
		reports, submits int
	}{
		{"already credited", "already", 0, 0},
		{"empty card but paid", "already", 1, 0},
		{"stale button but paid", "already", 1, 0},
		{"retry then button", "checked", 1, 1},
		{"report timeout", "unverified", 1, 0},
		{"no proof", "unverified", 1, 0},
		{"challenge", "captcha_required", 1, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := testStore(t)
			now := time.Now()
			c := testCredential()
			raw, _ := json.Marshal(c)
			a := localAccount{raw: raw, c: c}
			ctl := testControl(t, map[string][]byte{"fixture.json": raw})
			if err := updatePolicy(func(j *journal) bool { j.Settings.Auto = true; j.Settings.Hour = 0; return true }); err != nil {
				t.Fatal(err)
			}
			reports, submits, starts := 0, 0, 0
			paid := tc.name == "already credited"
			ctl.sender = fakeSender(func(req pluginapi.HTTPRequest) (pluginapi.HTTPResponse, error) {
				ok := func(body string) pluginapi.HTTPResponse {
					return pluginapi.HTTPResponse{StatusCode: 200, Body: []byte(body)}
				}
				if tc.name == "challenge" && reports > 0 {
					t.Fatal("request after challenge")
				}
				switch {
				case strings.Contains(req.URL, recordsPath):
					if paid {
						return rewardLedger(now), nil
					}
					return emptyLedger(), nil
				case strings.Contains(req.URL, reportPath):
					if policySnapshot().Checkins[a.key()].Result != "unverified" || string(req.Body) != `{"event_type":"cold_start","biz_event_name":"cold_start"}` {
						t.Fatal("startup not reserved or wrong report")
					}
					reports++
					if tc.name == "report timeout" {
						return pluginapi.HTTPResponse{}, errors.New("timeout")
					}
					if tc.name == "challenge" {
						return ok(`{"code":710022004}`), nil
					}
					return ok(`{"code":0}`), nil
				case strings.Contains(req.URL, landingPath):
					if paid || tc.name == "report timeout" && reports > 0 {
						t.Fatal("unexpected landing")
					}
					if string(req.Body) != `{}` {
						if reports != 1 || string(req.Body) != `{"scene":"cold_start"}` {
							t.Fatal("wrong scene")
						}
						starts++
						switch tc.name {
						case "retry then button":
							if starts == 1 {
								return ok(`{"code":0,"data":{"need_retry":true}}`), nil
							}
							return ok(openLanding), nil
						case "stale button but paid":
							paid = true
							return ok(openLanding), nil
						case "empty card but paid":
							paid = true
						}
					}
					return ok(`{"code":0,"data":{"chosen_type":0}}`), nil
				case strings.Contains(req.URL, checkinPath):
					if string(req.Body) != `{"scene":"today-v7"}` || starts != 2 {
						t.Fatal("wrong button")
					}
					submits++
					paid = true
					return ok(`{"code":0,"data":{"checked_in":true}}`), nil
				default:
					return ok(`{"code":0,"data":{}}`), nil
				}
			})
			readActivity(a, ctl.sender, now)
			if reports != 0 || submits != 0 {
				t.Fatal("passive read triggered check-in")
			}
			runDue(ctl, now, nil)
			if err := loadJournal(dir); err != nil {
				t.Fatal(err)
			}
			runDue(ctl, now, nil)
			got := claim(a, ctl.sender, now)
			if got != tc.want || reports != tc.reports || submits != tc.submits {
				t.Fatalf("got %s reports %d submits %d", got, reports, submits)
			}
			if paid && policySnapshot().Checkins[a.key()].Points != 200 {
				t.Fatal("lost credit")
			}
			if got == "unverified" {
				paid = true
				readActivity(a, ctl.sender, now)
				if v := accountView(a)["checkin"].(checkinRecord); v.Result != "already" || v.Points != 200 {
					t.Fatal("late reward not reconciled")
				}
			}
		})
	}
}

func TestLedgerBeforeMutations(t *testing.T) {
	testStore(t)
	c := testCredential()
	raw, _ := json.Marshal(c)
	a := localAccount{raw: raw, c: c}
	now := time.Now().In(shanghai)
	start := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, shanghai)
	ledger := rewardLedger(start.Add(-time.Millisecond))
	sender := fakeSender(func(req pluginapi.HTTPRequest) (pluginapi.HTTPResponse, error) {
		if !strings.Contains(req.URL, recordsPath) {
			t.Fatal("unexpected request")
		}
		return ledger, nil
	})
	if p, s := dailyReward(a, sender, now); p != 0 || s != "" {
		t.Fatal("yesterday counted")
	}
	ledger = rewardLedger(start)
	if p, s := dailyReward(a, sender, now); p != 200 || s != "" {
		t.Fatal("midnight credit missed")
	}
	for _, bad := range []string{`{"code":0,"data":{}}`, `{"code":0,"data":{"records":[],"has_more":true}}`, strings.Replace(string(ledger.Body), "daily_signin", "unrelated", 1), strings.Replace(string(ledger.Body), `"pc"`, `"mobile"`, 1), strings.Replace(string(ledger.Body), `"200"`, `"-1"`, 1)} {
		ledger.Body = []byte(bad)
		if claim(a, sender, now) != "activity_unknown" || len(policySnapshot().Checkins) != 0 {
			t.Fatal("unsafe preflight")
		}
	}
}
