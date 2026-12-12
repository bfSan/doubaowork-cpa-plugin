package main

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func TestQuotaFetchNormalizesSummaryOverviewCards(t *testing.T) {
	c := testCredential()
	credRaw, _ := json.Marshal(c)

	sender := fakeSender(func(req pluginapi.HTTPRequest) (pluginapi.HTTPResponse, error) {
		switch {
		case strings.Contains(req.URL, quotaSummaryPath):
			return pluginapi.HTTPResponse{
				StatusCode: 200,
				Body: []byte(`{
					"code": 0,
					"data": {
						"current_subscription": {"display": {"product_name": "个人订阅", "short_name": "免费体验"}},
						"incentive_quota_section": {
							"entitlement_count": 2,
							"usage_exhausted": false,
							"window_limit_groups": [{
								"feature_group": "doubao_activity_reward_quota",
								"feature_group_name": "活动赠送额度",
								"window_limits": [{
									"used_amount": "800",
									"total_amount": "4,800",
									"used_percent": 17,
									"end_time": 1798323946594,
									"window_type": 3
								}]
							}]
						},
						"quota_remaining_amount": "4,000"
					}
				}`),
			}, nil
		case strings.Contains(req.URL, quotaOverviewPath):
			return pluginapi.HTTPResponse{
				StatusCode: 200,
				Body:       []byte(`{"code":0,"data":{"is_membership_gift":true,"current_subscription":{"display":{"short_name":"标准套餐"}}}}`),
			}, nil
		case strings.Contains(req.URL, quotaCardsPath):
			return pluginapi.HTTPResponse{
				StatusCode: 200,
				Body:       []byte(`{"code":0,"data":{"cards":[{"card_key":"bonus_1","source_display_text":"活动卡","expire_time":"2026-12-31T00:00:00Z","usable_on_current_device":true,"track_params":{"card_balance":"5"}}]}}`),
			}, nil
		default:
			t.Fatalf("unexpected quota request: %s", req.URL)
			return pluginapi.HTTPResponse{}, nil
		}
	})

	resp, err := quotaFetch(pluginapi.QuotaFetchRequest{StorageJSON: credRaw}, sender)
	if err != nil {
		t.Fatalf("quotaFetch error: %v", err)
	}
	if resp.Subscription == nil || resp.Subscription.Plan != "标准套餐 (Gift)" || resp.Subscription.TierName != "Doubao Work" {
		t.Fatalf("subscription = %#v", resp.Subscription)
	}
	if len(resp.Groups) != 1 || len(resp.Groups[0].Buckets) != 2 {
		t.Fatalf("groups = %#v", resp.Groups)
	}
	b0 := resp.Groups[0].Buckets[0]
	if b0.Window != "活动赠送额度" || b0.Description != "4,000 / 4,800 credits left" || b0.ResetTime == "" {
		t.Fatalf("bucket 0 = %#v", b0)
	}
	b1 := resp.Groups[0].Buckets[1]
	if b1.Window != "活动卡" || b1.Description != "5 uses left" || b1.ResetTime != "2026-12-31T00:00:00Z" {
		t.Fatalf("bucket 1 = %#v", b1)
	}
}

func TestQuotaFetchUnauthorized(t *testing.T) {
	testStore(t)
	c := testCredential()
	credRaw, _ := json.Marshal(c)

	sender := fakeSender(func(req pluginapi.HTTPRequest) (pluginapi.HTTPResponse, error) {
		return pluginapi.HTTPResponse{
			StatusCode: 200,
			Body:       []byte(`{"code":710012001,"msg":"login invalid"}`),
		}, nil
	})
	if _, err := quotaFetch(pluginapi.QuotaFetchRequest{StorageJSON: credRaw}, sender); statusOf(err) != 401 {
		t.Fatalf("expected 401 for expired quota call, got %d (%v)", statusOf(err), err)
	}
}
