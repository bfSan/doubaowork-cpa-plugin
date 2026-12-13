package main

import (
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

const (
	quotaSummaryPath  = "/alice/commerce/sale/subscription/quota/summary/"
	quotaOverviewPath = "/alice/commerce/sale/subscription/overview/"
	quotaCardsPath    = "/alice/commerce/marketing/card/list/"
)

func quotaDescription() pluginapi.QuotaDescribeResponse {
	return pluginapi.QuotaDescribeResponse{
		SupportedProviders: []string{credentialProvider},
		DisplayName:        "Doubao Work",
		SupportsReset:      false,
	}
}

func quotaReset() pluginapi.QuotaResetResponse {
	return pluginapi.QuotaResetResponse{
		Success: false,
		Message: "Doubao Work credits reset on Doubao's own subscription cycle",
	}
}

type doubaoSubscription struct {
	EndTime json.RawMessage `json:"end_time"`
	IsGift  bool            `json:"is_gift"`
	Display *struct {
		ProductName string `json:"product_name"`
		ShortName   string `json:"short_name"`
	} `json:"display"`
}

type doubaoWindowLimit struct {
	WindowType         int             `json:"window_type"`
	UsedAmount         json.RawMessage `json:"used_amount"`
	TotalAmount        json.RawMessage `json:"total_amount"`
	UsedPercent        json.RawMessage `json:"used_percent"`
	LessThanOnePercent bool            `json:"less_than_one_percent"`
	StartTime          json.RawMessage `json:"start_time"`
	EndTime            json.RawMessage `json:"end_time"`
}

type doubaoLimitGroup struct {
	FeatureGroup     string              `json:"feature_group"`
	FeatureGroupName string              `json:"feature_group_name"`
	WindowLimits     []doubaoWindowLimit `json:"window_limits"`
}

type doubaoLimitSection struct {
	EntitlementCount  int                `json:"entitlement_count"`
	UsageExhausted    bool               `json:"usage_exhausted"`
	WindowLimitGroups []doubaoLimitGroup `json:"window_limit_groups"`
}

type doubaoQuotaSummaryData struct {
	CurrentSubscription          *doubaoSubscription `json:"current_subscription"`
	WindowLimitSection           *doubaoLimitSection `json:"window_limit_section"`
	IncentiveQuotaSection        *doubaoLimitSection `json:"incentive_quota_section"`
	EnterpriseWindowLimitSection *doubaoLimitSection `json:"enterprise_window_limit_section"`
	QuotaRemainingAmount         json.RawMessage     `json:"quota_remaining_amount"`
	IsMembershipGift             bool                `json:"is_membership_gift"`
}

type doubaoQuotaOverviewData struct {
	CurrentSubscription *doubaoSubscription `json:"current_subscription"`
	IsMembershipGift    bool                `json:"is_membership_gift"`
}

type doubaoCard struct {
	CardKey               string `json:"card_key"`
	SourceDisplayText     string `json:"source_display_text"`
	ExpireTime            string `json:"expire_time"`
	UsableOnCurrentDevice *bool  `json:"usable_on_current_device"`
	TrackParams           struct {
		CardBalance json.RawMessage `json:"card_balance"`
	} `json:"track_params"`
}

// quotaFetch reads Doubao Work subscription, activity bonus, enterprise, and
// card quotas using strictly read-only endpoints. It never invokes check-in
// mutation endpoints or mutates credential state.
func quotaFetch(req pluginapi.QuotaFetchRequest, sender httpSender) (pluginapi.QuotaFetchResponse, error) {
	var out pluginapi.QuotaFetchResponse
	c, err := readCredential(req.StorageJSON)
	if err != nil {
		return out, pluginabiError("invalid_auth", "invalid Doubao Work credential", http.StatusUnauthorized)
	}
	if disabledJSON(req.StorageJSON) {
		return out, pluginabiError("disabled", "credential disabled", 403)
	}
	if err := guardSession(c); err != nil {
		return out, err
	}
	now := nowFunc()
	read := func(path string, body any, target any) error {
		raw, err := postWebJSON(sender, c, path, body, now)
		if err == nil {
			var env struct {
				Code      *int            `json:"code"`
				ErrorCode int             `json:"error_code"`
				Data      json.RawMessage `json:"data"`
			}
			if json.Unmarshal(raw, &env) != nil || env.Code == nil || *env.Code != 0 || env.ErrorCode != 0 {
				err = classifyUpstream(200, nil, raw)
			} else if !objectJSON(string(env.Data)) || json.Unmarshal(env.Data, target) != nil {
				err = pluginabiError("usage_error", "invalid Doubao Work quota response", 502)
			}
		}
		if err != nil {
			observeError(c.UID, statusOf(err))
			accountsRuntime.Lock()
			key := accountKey(c.UID)
			o := accountsRuntime.byKey[key]
			o.Stale = true
			accountsRuntime.byKey[key] = o
			accountsRuntime.Unlock()
			if f, ok := err.(*upstreamFailure); ok {
				return decisionError(f)
			}
			return pluginabiError("usage_error", "Doubao Work quota read failed", 502)
		}
		return nil
	}
	// An unexpected response must stop subsequent requests, even on an
	// auxiliary endpoint. Never infer that a partial read means recovery.
	var summary doubaoQuotaSummaryData
	var overview doubaoQuotaOverviewData
	var cards struct {
		Cards []doubaoCard `json:"cards"`
	}
	product := map[string]string{"product_line": "membership"}
	if err := read(quotaSummaryPath, product, &summary); err != nil {
		return out, err
	}
	if depleted, known := balanceState(summary, now); known && depleted {
		q := normalizeDoubaoQuota(summary, overview, nil)
		observeBalance(c.UID, q, summary)
		return q, nil
	}
	if err := read(quotaOverviewPath, product, &overview); err != nil {
		return out, err
	}
	if err := read(quotaCardsPath, map[string]any{"status_in": []int{1, 2, 3, 4}, "with_limit_status": true}, &cards); err != nil {
		return out, err
	}
	if summary.CurrentSubscription == nil {
		summary.CurrentSubscription = overview.CurrentSubscription
	}
	q := normalizeDoubaoQuota(summary, overview, cards.Cards)
	observeBalance(c.UID, q, summary)
	return q, nil
}

// Only live chat windows are relevant. An ambiguous window, stale timestamp or
// conflict with an explicit aggregate is not evidence of depletion or recovery.
func balanceState(s doubaoQuotaSummaryData, now time.Time) (bool, bool) {
	total, known := parseQuotaNumber(s.QuotaRemainingAmount)
	full, available := false, false
	for _, sec := range []*doubaoLimitSection{s.WindowLimitSection, s.IncentiveQuotaSection} {
		if sec == nil {
			continue
		}
		for _, g := range sec.WindowLimitGroups {
			if g.FeatureGroup != "monthly_quota" && g.FeatureGroup != "doubao_activity_reward_quota" {
				continue
			}
			for _, w := range g.WindowLimits {
				start, _ := time.Parse(time.RFC3339, parseQuotaTime(w.StartTime))
				end, _ := time.Parse(time.RFC3339, parseQuotaTime(w.EndTime))
				if start.After(now) || !end.IsZero() && !end.After(now) {
					continue
				}
				used, u := parseQuotaNumber(w.UsedAmount)
				limit, l := parseQuotaNumber(w.TotalAmount)
				if !u || !l || limit <= 0 {
					continue
				}
				if used >= limit {
					full = true
				} else {
					available = true
				}
			}
		}
	}
	if known {
		if total == 0 && available || total > 0 && full && !available {
			return false, false
		}
		return total == 0, true
	}
	return full && !available, full != available
}

// The SDK buckets carry remaining credits, not the original amounts or period.
// Keep one unambiguous subscription window for the private panel only.
type monthlyUsage struct {
	Used  float64 `json:"used"`
	Total float64 `json:"total"`
	Start string  `json:"start,omitempty"`
	End   string  `json:"end,omitempty"`
}

func panelMonthlyUsage(section *doubaoLimitSection, now time.Time) *monthlyUsage {
	if section == nil {
		return nil
	}
	var month *monthlyUsage
	for _, g := range section.WindowLimitGroups {
		if g.FeatureGroup != "monthly_quota" {
			continue
		}
		for _, w := range g.WindowLimits {
			start, end := parseQuotaTime(w.StartTime), parseQuotaTime(w.EndTime)
			from, _ := time.Parse(time.RFC3339, start)
			until, _ := time.Parse(time.RFC3339, end)
			if from.After(now) || !until.IsZero() && !until.After(now) {
				continue
			}
			used, u := parseQuotaNumber(w.UsedAmount)
			total, t := parseQuotaNumber(w.TotalAmount)
			if month != nil || !u || !t || total <= 0 || used > total {
				return nil
			}
			month = &monthlyUsage{Used: used, Total: total, Start: start, End: end}
		}
	}
	return month
}

func normalizeDoubaoQuota(summary doubaoQuotaSummaryData, overview doubaoQuotaOverviewData, cards []doubaoCard) pluginapi.QuotaFetchResponse {
	sub := overview.CurrentSubscription
	if sub == nil {
		sub = summary.CurrentSubscription
	}
	gifted := overview.IsMembershipGift || summary.IsMembershipGift || (sub != nil && sub.IsGift)

	out := pluginapi.QuotaFetchResponse{
		Subscription: &pluginapi.QuotaSubscription{
			Plan:     quotaPlanName(sub, gifted),
			TierName: "Doubao Work",
		},
	}

	group := pluginapi.QuotaGroup{DisplayName: "Doubao Work"}
	sections := []struct {
		key     string
		label   string
		section *doubaoLimitSection
	}{
		{"subscription", "Subscription credits", summary.WindowLimitSection},
		{"bonus", "Bonus credits", summary.IncentiveQuotaSection},
		{"enterprise", "Enterprise credits", summary.EnterpriseWindowLimitSection},
	}

	for _, sec := range sections {
		if sec.section == nil || len(sec.section.WindowLimitGroups) == 0 {
			continue
		}
		for gIdx, g := range sec.section.WindowLimitGroups {
			baseLabel := firstNonEmpty(g.FeatureGroupName, sec.label)
			for wIdx, w := range g.WindowLimits {
				windowLabel := baseLabel
				if len(g.WindowLimits) > 1 {
					wt := w.WindowType
					if wt == 0 {
						wt = wIdx + 1
					}
					windowLabel = fmt.Sprintf("%s #%d", baseLabel, wt)
				}
				used, hasUsed := parseQuotaNumber(w.UsedAmount)
				total, hasTotal := parseQuotaNumber(w.TotalAmount)
				usedPct, hasPct := parseQuotaNumber(w.UsedPercent)
				reset := parseQuotaTime(w.EndTime)

				var bucket pluginapi.QuotaBucket
				bucket.Window = windowLabel
				bucket.ResetTime = reset

				metricKey := fmt.Sprintf("%s_%d_%d", sec.key, gIdx, wIdx)
				switch {
				case hasTotal && total > 0 && hasUsed:
					left := math.Max(0, total-used)
					bucket.RemainingFraction = clamp01(left / total)
					bucket.Description = fmt.Sprintf("%s / %s credits left", formatQuotaAmount(left), formatQuotaAmount(total))
					out.Summary = append(out.Summary, pluginapi.QuotaMetric{
						Key:    metricKey,
						Label:  windowLabel,
						Value:  left,
						Unit:   "credits",
						Format: "number",
					})
				case hasPct:
					rem := clamp01((100 - usedPct) / 100)
					bucket.RemainingFraction = rem
					if w.LessThanOnePercent {
						bucket.Description = "<1% used"
					} else {
						bucket.Description = fmt.Sprintf("%.0f%% remaining", rem*100)
					}
					out.Summary = append(out.Summary, pluginapi.QuotaMetric{
						Key:    metricKey,
						Label:  windowLabel,
						Value:  math.Round(rem * 100),
						Unit:   "%",
						Format: "percent",
					})
				default:
					continue
				}
				group.Buckets = append(group.Buckets, bucket)
			}
		}
	}

	for idx, card := range cards {
		if card.UsableOnCurrentDevice != nil && !*card.UsableOnCurrentDevice {
			continue
		}
		remain, ok := parseQuotaNumber(card.TrackParams.CardBalance)
		if !ok {
			continue
		}
		name := firstNonEmpty(card.SourceDisplayText, "Bonus card")
		bucket := pluginapi.QuotaBucket{
			Window:            name,
			RemainingFraction: 1,
			Description:       "Active card",
		}
		if ok {
			if remain <= 0 {
				bucket.RemainingFraction = 0
			}
			bucket.Description = fmt.Sprintf("%s uses left", formatQuotaAmount(remain))
			out.Summary = append(out.Summary, pluginapi.QuotaMetric{
				Key:    fmt.Sprintf("card_%d", idx),
				Label:  name,
				Value:  remain,
				Unit:   "uses",
				Format: "number",
			})
		}
		if card.ExpireTime != "" {
			if t, err := time.Parse(time.RFC3339, strings.TrimSpace(card.ExpireTime)); err == nil {
				bucket.ResetTime = t.UTC().Format(time.RFC3339)
			}
		}
		group.Buckets = append(group.Buckets, bucket)
	}

	if len(group.Buckets) == 0 {
		if rem, ok := parseQuotaNumber(summary.QuotaRemainingAmount); ok && rem >= 0 {
			pct := float64(1)
			if rem == 0 {
				pct = 0
			}
			group.Buckets = append(group.Buckets, pluginapi.QuotaBucket{
				Window:            "Credits",
				RemainingFraction: pct,
				Description:       fmt.Sprintf("%s credits left", formatQuotaAmount(rem)),
			})
			out.Summary = append(out.Summary, pluginapi.QuotaMetric{
				Key:    "credits",
				Label:  "Credits",
				Value:  rem,
				Unit:   "credits",
				Format: "number",
			})
		}
	}
	if len(group.Buckets) == 0 {
		return out
	}
	out.Groups = append(out.Groups, group)
	return out
}

func quotaPlanName(sub *doubaoSubscription, gifted bool) string {
	base := "Doubao Work"
	if sub != nil && sub.Display != nil {
		base = firstNonEmpty(sub.Display.ShortName, sub.Display.ProductName, base)
	}
	if gifted && !strings.Contains(base, "赠送") && !strings.Contains(strings.ToLower(base), "gift") {
		return base + " (Gift)"
	}
	return base
}

func parseQuotaNumber(raw json.RawMessage) (float64, bool) {
	if len(raw) == 0 || strings.TrimSpace(string(raw)) == "null" {
		return 0, false
	}
	var n float64
	if json.Unmarshal(raw, &n) == nil && !math.IsNaN(n) && !math.IsInf(n, 0) && n >= 0 {
		return n, true
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		s = strings.ReplaceAll(strings.TrimSpace(s), ",", "")
		if s == "" {
			return 0, false
		}
		if parsed, err := strconv.ParseFloat(s, 64); err == nil && !math.IsNaN(parsed) && !math.IsInf(parsed, 0) && parsed >= 0 {
			return parsed, true
		}
	}
	return 0, false
}

func parseQuotaTime(raw json.RawMessage) string {
	n, ok := parseQuotaNumber(raw)
	if !ok || n <= 0 {
		return ""
	}
	sec := int64(n)
	if n >= 1e12 {
		return time.UnixMilli(int64(n)).UTC().Format(time.RFC3339)
	}
	return time.Unix(sec, 0).UTC().Format(time.RFC3339)
}

func formatQuotaAmount(v float64) string {
	var text string
	if v == math.Trunc(v) {
		text = fmt.Sprintf("%.0f", v)
	} else {
		text = fmt.Sprintf("%.2f", v)
	}
	whole, frac, hasFrac := strings.Cut(text, ".")
	var b strings.Builder
	for i := 0; i < len(whole); i++ {
		if i > 0 && (len(whole)-i)%3 == 0 {
			b.WriteByte(',')
		}
		b.WriteByte(whole[i])
	}
	if hasFrac {
		b.WriteByte('.')
		b.WriteString(frac)
	}
	return b.String()
}

func clamp01(v float64) float64 {
	return math.Max(0, math.Min(1, v))
}
