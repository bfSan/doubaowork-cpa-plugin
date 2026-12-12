package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

const (
	modelIDPrefix  = "doubao-"
	briefListPath  = "/alice/slot/action_bar_v3/brief_list"
	chatPagePath   = "/chat"
	modelCacheTTL  = 5 * time.Minute
	defaultModeID  = "3"
	defaultAgentMd = 1
)

// effortByLevel maps Doubao's numeric reasoning_effort levels to OpenAI effort names.
var effortByLevel = map[int]string{
	3: "low",
	4: "medium",
	5: "high",
	6: "xhigh",
	7: "max",
	8: "auto",
}

// doubaoModel represents one normalized Doubao Work office model entry.
type doubaoModel struct {
	ID            string
	Vision        bool
	Name          string
	Key           string
	ItemID        int
	ModeID        string
	AgentMode     int
	Context       int64
	ExtraParams   map[string]any
	Levels        map[string]int
	EffortOrder   []string
	DefaultEffort string
	Tag           string
}

var (
	digitsOnlyRE    = regexp.MustCompile(`^\d+$`)
	dateSuffixRE    = regexp.MustCompile(`-\d{6}$`)
	validSlugChars  = regexp.MustCompile(`^[a-zA-Z0-9-]+$`)
	nonSlugCharsRE  = regexp.MustCompile(`[^a-zA-Z0-9.]+`)
	hasASCIIAlphaRE = regexp.MustCompile(`[a-z]`)
	modelPrefixRE   = regexp.MustCompile(`^[a-z0-9-]+/(.+)$`)
)

func slugifyModel(name, key string) string {
	key = strings.TrimSpace(key)
	if digitsOnlyRE.MatchString(key) {
		switch key {
		case "0":
			return "fast"
		case "3":
			return "expert"
		case "5":
			return "pro"
		case "9":
			return "auto"
		}
		fromName := strings.Trim(strings.ToLower(nonSlugCharsRE.ReplaceAllString(name, "-")), "-")
		if hasASCIIAlphaRE.MatchString(fromName) {
			return fromName
		}
		return "mode-" + key
	}
	fromKey := strings.TrimPrefix(key, "person-")
	fromKey = dateSuffixRE.ReplaceAllString(fromKey, "")
	base := name
	if validSlugChars.MatchString(fromKey) {
		base = fromKey
	}
	return strings.Trim(strings.ToLower(nonSlugCharsRE.ReplaceAllString(base, "-")), "-")
}

type briefModelItem struct {
	SupportImage         bool           `json:"support_image"`
	InputModalities      []string       `json:"input_modalities"`
	ModelItemKey         string         `json:"model_item_key"`
	Name                 string         `json:"name"`
	ItemID               int            `json:"item_id"`
	AgentMode            *int           `json:"agent_mode"`
	ConversationModeList []string       `json:"conversation_mode_list"`
	ModelExtraParams     map[string]any `json:"model_extra_params"`
	SubscribeConfig      *struct {
		NeedUpgrade bool `json:"need_upgrade"`
	} `json:"subscribe_config"`
	ReasoningEffortConfig *struct {
		DefaultLevel int `json:"default_level"`
		OptionList   []struct {
			Level int    `json:"level"`
			Name  string `json:"name"`
		} `json:"option_list"`
	} `json:"reasoning_effort_config"`
	TagList []struct {
		Text string `json:"text"`
		Type int    `json:"type"`
	} `json:"tag_list"`
}

type briefModeItem struct {
	ModeID                  json.RawMessage `json:"mode_id"`
	AgentMode               int             `json:"agent_mode"`
	DefaultConversationMode string          `json:"default_conversation_mode"`
	ModelList               struct {
		ItemList []briefModelItem `json:"item_list"`
	} `json:"model_list"`
}

type menuConfV2 struct {
	ModeList struct {
		ItemList []briefModeItem `json:"item_list"`
	} `json:"mode_list"`
}

func rawIDString(raw json.RawMessage) string {
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return strings.TrimSpace(s)
	}
	var n json.Number
	if json.Unmarshal(raw, &n) == nil {
		return n.String()
	}
	return ""
}

func parseMenuConfV2(mc menuConfV2) []doubaoModel {
	var workMode *briefModeItem
	for i := range mc.ModeList.ItemList {
		m := &mc.ModeList.ItemList[i]
		if m.DefaultConversationMode == "office" && len(m.ModelList.ItemList) > 0 {
			workMode = m
			break
		}
	}
	if workMode == nil {
		for i := range mc.ModeList.ItemList {
			m := &mc.ModeList.ItemList[i]
			if m.AgentMode == 1 && m.DefaultConversationMode == "" && len(m.ModelList.ItemList) > 0 {
				workMode = m
				break
			}
		}
	}
	if workMode == nil {
		return nil
	}
	modeID := firstNonEmpty(rawIDString(workMode.ModeID), defaultModeID)
	modeAgent := workMode.AgentMode
	if modeAgent == 0 {
		modeAgent = defaultAgentMd
	}
	seen := map[string]string{}
	out := make([]doubaoModel, 0, len(workMode.ModelList.ItemList))
	for _, item := range workMode.ModelList.ItemList {
		if item.SubscribeConfig != nil && item.SubscribeConfig.NeedUpgrade {
			continue
		}
		key := strings.TrimSpace(item.ModelItemKey)
		if key == "" {
			continue
		}
		if len(item.ConversationModeList) > 0 && !containsString(item.ConversationModeList, "office") {
			continue
		}
		name := firstNonEmpty(item.Name, key)
		id := modelIDPrefix + slugifyModel(name, key)
		if !modelIDPattern.MatchString(id) || id == "doubao-seed-2.1-pro" || id == "doubao-seed-2.1-turbo" || id == "doubao-seed-evolving" {
			continue
		}
		if prev, dup := seen[id]; dup {
			if prev != key {
				return nil
			}
			continue
		}
		seen[id] = key

		agentMode := modeAgent
		if item.AgentMode != nil && *item.AgentMode > 1 {
			continue
		}
		if item.AgentMode != nil && *item.AgentMode != 0 {
			agentMode = *item.AgentMode
		}
		levels := map[string]int{}
		var order []string
		defLevel := 0
		if item.ReasoningEffortConfig != nil {
			defLevel = item.ReasoningEffortConfig.DefaultLevel
			for _, opt := range item.ReasoningEffortConfig.OptionList {
				if effort, ok := effortByLevel[opt.Level]; ok {
					if _, exists := levels[effort]; !exists {
						levels[effort] = opt.Level
						order = append(order, effort)
					}
				}
			}
		}
		defEffort := effortByLevel[defLevel]
		if defEffort == "" || levels[defEffort] == 0 {
			if len(order) > 0 {
				defEffort = order[0]
			}
		}

		extra := map[string]any{}
		for k, v := range item.ModelExtraParams {
			extra[k] = v
		}
		ctxLen := parseWindowSize(extra["total_window_size"])
		if ctxLen <= 0 {
			ctxLen = 256_000
		}
		if _, ok := extra["total_window_size"]; !ok {
			extra["total_window_size"] = strconv.FormatInt(ctxLen, 10)
		}
		if _, ok := extra["memory_profile"]; !ok {
			if ctxLen >= 300_000 {
				extra["memory_profile"] = "300k_230"
			} else {
				extra["memory_profile"] = "256k"
			}
		}
		tag := ""
		if len(item.TagList) > 0 {
			tag = strings.TrimSpace(item.TagList[0].Text)
		}

		out = append(out, doubaoModel{
			ID:            id,
			Vision:        item.SupportImage || containsString(item.InputModalities, "image") || extra["support_image"] == true,
			Name:          name,
			Key:           key,
			ItemID:        item.ItemID,
			ModeID:        modeID,
			AgentMode:     agentMode,
			Context:       ctxLen,
			ExtraParams:   extra,
			Levels:        levels,
			EffortOrder:   order,
			DefaultEffort: defEffort,
			Tag:           tag,
		})
	}
	return out
}

func parseWindowSize(v any) int64 {
	switch x := v.(type) {
	case float64:
		if x > 0 {
			return int64(x)
		}
	case int64:
		if x > 0 {
			return x
		}
	case string:
		if n, err := strconv.ParseInt(strings.TrimSpace(x), 10, 64); err == nil && n > 0 {
			return n
		}
	}
	return 0
}

func containsString(list []string, target string) bool {
	for _, s := range list {
		if s == target {
			return true
		}
	}
	return false
}

// parseBriefListModels parses the JSON response from
// POST /alice/slot/action_bar_v3/brief_list (with CLI aid=1072024 params).
func parseBriefListModels(raw []byte) []doubaoModel {
	var resp struct {
		Data struct {
			EntryList []struct {
				ActionType       int    `json:"action_type"`
				ActionBarKey     string `json:"action_bar_key"`
				ActiveSwitchConf *struct {
					MenuConfV2 *menuConfV2 `json:"menu_conf_v2"`
				} `json:"active_switch_conf"`
			} `json:"entry_list"`
		} `json:"data"`
	}
	if json.Unmarshal(raw, &resp) != nil {
		return nil
	}
	for _, entry := range resp.Data.EntryList {
		if entry.ActiveSwitchConf == nil || entry.ActiveSwitchConf.MenuConfV2 == nil {
			continue
		}
		if entry.ActionType == 11 || entry.ActionBarKey == "coco_deep_thinking" {
			if models := parseMenuConfV2(*entry.ActiveSwitchConf.MenuConfV2); len(models) > 0 {
				return models
			}
		}
	}
	for _, entry := range resp.Data.EntryList {
		if entry.ActiveSwitchConf != nil && entry.ActiveSwitchConf.MenuConfV2 != nil {
			if models := parseMenuConfV2(*entry.ActiveSwitchConf.MenuConfV2); len(models) > 0 {
				return models
			}
		}
	}
	return nil
}

// parseSSRModels extracts office models from /chat SSR HTML containing
// "modeSelectData": { "menuConfV2": ... } as a fallback if brief_list fails.
func parseSSRModels(htmlText string) []doubaoModel {
	const needle = `"modeSelectData"`
	for at := 0; ; {
		found := strings.Index(htmlText[at:], needle)
		if found < 0 {
			return nil
		}
		i := at + found + len(needle)
		at = i
		for i < len(htmlText) && (htmlText[i] == ' ' || htmlText[i] == '\t' || htmlText[i] == '\r' || htmlText[i] == '\n') {
			i++
		}
		if i >= len(htmlText) || htmlText[i] != ':' {
			continue
		}
		i++
		for i < len(htmlText) && (htmlText[i] == ' ' || htmlText[i] == '\t' || htmlText[i] == '\r' || htmlText[i] == '\n') {
			i++
		}
		if i >= len(htmlText) || htmlText[i] != '{' {
			continue
		}
		end := endOfJSONObject(htmlText, i)
		if end < 0 {
			continue
		}
		var holder struct {
			MenuConfV2 *menuConfV2 `json:"menuConfV2"`
			MenuSnake  *menuConfV2 `json:"menu_conf_v2"`
		}
		if json.Unmarshal([]byte(htmlText[i:end]), &holder) != nil {
			continue
		}
		if holder.MenuConfV2 != nil {
			if models := parseMenuConfV2(*holder.MenuConfV2); len(models) > 0 {
				return models
			}
		}
		if holder.MenuSnake != nil {
			if models := parseMenuConfV2(*holder.MenuSnake); len(models) > 0 {
				return models
			}
		}
	}
}

func endOfJSONObject(src string, start int) int {
	depth := 0
	inStr := false
	escaped := false
	for i := start; i < len(src); i++ {
		c := src[i]
		if escaped {
			escaped = false
			continue
		}
		if inStr && c == '\\' {
			escaped = true
			continue
		}
		if c == '"' {
			inStr = !inStr
			continue
		}
		if inStr {
			continue
		}
		switch c {
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				return i + 1
			}
		}
	}
	return -1
}

type cachedModels struct {
	stale   bool
	failure string
	blocked bool
	at      time.Time
	models  []doubaoModel
}

var (
	modelCacheMu sync.Mutex
	modelCache   = map[string]cachedModels{}
)

func cachedList(uid string) ([]doubaoModel, bool) {
	modelCacheMu.Lock()
	defer modelCacheMu.Unlock()
	entry, ok := modelCache[uid]
	if !ok || entry.stale || entry.blocked || nowFunc().Sub(entry.at) > modelCacheTTL {
		return nil, false
	}
	return entry.models, true
}

func storeList(uid string, models []doubaoModel) {
	modelCacheMu.Lock()
	modelCache[uid] = cachedModels{at: nowFunc(), models: models}
	modelCacheMu.Unlock()
}

func clearModelCache() {
	modelCacheMu.Lock()
	modelCache = map[string]cachedModels{}
	modelCacheMu.Unlock()
}

// Never publish unobserved models or borrow another account’s catalog.
func fetchModels(sender httpSender, c credential) []doubaoModel {
	if cached, ok := cachedList(c.UID); ok {
		return applyModelOrder(filterExcludedModels(cached), true)
	}
	live, _ := reloadModels(sender, c)
	return applyModelOrder(filterExcludedModels(live), true)
}
func reloadModels(sender httpSender, c credential) ([]doubaoModel, error) {
	if err := guardSession(c); err != nil {
		return nil, err
	}
	live, err := liveModels(sender, c)
	if err == nil {
		storeList(c.UID, live)
		return live, nil
	}
	status := statusOf(err)
	observeError(c.UID, status)
	modelCacheMu.Lock()
	defer modelCacheMu.Unlock()
	old := modelCache[c.UID]
	old.stale = true
	old.failure = "catalog_unavailable"
	if status == 401 || status == 403 || status == 429 || status == 409 {
		old.blocked = true
		old.failure = "access_or_mapping_changed"
	}
	modelCache[c.UID] = old
	if old.blocked || nowFunc().Sub(old.at) > 24*time.Hour {
		return nil, err
	}
	return old.models, err
}

func liveModels(sender httpSender, c credential) ([]doubaoModel, error) {
	now := nowFunc()
	// Primary path: CLI brief_list returns the full office model roster in JSON.
	endpoint := webHost + briefListPath + "?" + c.cliQueryParams().Encode()
	body, _ := json.Marshal(map[string]any{
		"bot_id":        c.effectiveBotID(),
		"language_code": "zh",
	})
	resp, err := sender.Do(pluginapi.HTTPRequest{
		Method:  "POST",
		URL:     endpoint,
		Headers: c.cliHeaders(endpoint, map[string]string{"Content-Type": "application/json"}, now),
		Body:    body,
	})
	if err == nil && resp.StatusCode == http.StatusOK {
		var env struct {
			Code *int            `json:"code"`
			Data json.RawMessage `json:"data"`
		}
		if json.Unmarshal(resp.Body, &env) == nil && env.Code != nil && *env.Code == 0 && len(env.Data) > 0 {
			if models := parseBriefListModels(resp.Body); len(models) > 0 {
				return models, nil
			}
			return nil, pluginabiError("empty_catalog", "no eligible work models or conflicting names", 409)
		}
	}
	if err == nil {
		return nil, classifyUpstream(resp.StatusCode, resp.Headers, resp.Body)
	}
	return nil, errors.New("Doubao Work model catalog unavailable")
}

func filterExcludedModels(models []doubaoModel) []doubaoModel {
	excluded := getConfig().ExcludeModels
	if len(excluded) == 0 {
		return models
	}
	skip := make(map[string]struct{}, len(excluded))
	for _, item := range excluded {
		skip[strings.ToLower(strings.TrimSpace(item))] = struct{}{}
	}
	out := make([]doubaoModel, 0, len(models))
	for _, m := range models {
		if _, hide := skip[strings.ToLower(m.ID)]; hide {
			continue
		}
		if _, hide := skip[strings.ToLower(m.Key)]; hide {
			continue
		}
		out = append(out, m)
	}
	return out
}

func modelInfo(m doubaoModel) pluginapi.ModelInfo {
	desc := "Doubao Work office model"
	if m.Tag != "" {
		desc = "Doubao Work (" + m.Tag + ")"
	}
	info := pluginapi.ModelInfo{
		ID:                         m.ID,
		Name:                       m.Name,
		DisplayName:                m.Name,
		Description:                desc,
		Object:                     "model",
		OwnedBy:                    credentialProvider,
		Type:                       credentialProvider,
		ContextLength:              m.Context,
		InputTokenLimit:            m.Context,
		SupportedInputModalities:   []string{"text"},
		SupportedOutputModalities:  []string{"text"},
		SupportedGenerationMethods: []string{"chat.completions"},
	}
	if m.Vision {
		info.SupportedInputModalities = append(info.SupportedInputModalities, "image")
	}
	if len(m.EffortOrder) > 0 {
		info.Thinking = &pluginapi.ThinkingSupport{
			Levels: append([]string(nil), m.EffortOrder...),
		}
	}
	return info
}

func modelResponse(models []doubaoModel) pluginapi.ModelResponse {
	out := pluginapi.ModelResponse{
		Provider: credentialProvider,
		Models:   make([]pluginapi.ModelInfo, 0, len(models)),
	}
	for _, m := range models {
		if strings.TrimSpace(m.ID) == "" {
			continue
		}
		out.Models = append(out.Models, modelInfo(m))
	}
	return out
}

func staticModels() pluginapi.ModelResponse {
	return modelResponse(nil)
}

func modelsForAuth(req pluginapi.AuthModelRequest, sender httpSender) (pluginapi.ModelResponse, error) {
	c, err := readCredential(req.StorageJSON)
	if err != nil {
		return pluginapi.ModelResponse{}, err
	}
	if disabledJSON(req.StorageJSON) {
		return staticModels(), nil
	}
	return modelResponse(fetchModels(sender, c)), nil
}

func trimModelPrefix(model string) string {
	model = strings.TrimSpace(model)
	if m := modelPrefixRE.FindStringSubmatch(model); m != nil {
		return m[1]
	}
	return model
}

func matchesModel(m doubaoModel, want string) bool {
	want = strings.TrimSpace(want)
	if want == "" {
		return false
	}
	if strings.EqualFold(m.ID, want) || strings.EqualFold(m.Key, want) || strings.EqualFold(m.Name, want) {
		return true
	}
	// Also allow omitting the "doubao-" prefix (e.g. "glm-5-4" -> "doubao-glm-5-4").
	if !strings.HasPrefix(strings.ToLower(want), modelIDPrefix) && strings.EqualFold(m.ID, modelIDPrefix+want) {
		return true
	}
	return false
}

func findModel(sender httpSender, c credential, model string) (doubaoModel, bool) {
	want := trimModelPrefix(model)
	for _, m := range fetchModels(sender, c) {
		if matchesModel(m, want) {
			return m, true
		}
	}
	return doubaoModel{}, false
}

// selectEffort resolves the reasoning effort level for a model, accepting
// effort names ("low".."max"/"auto") or numeric strings ("3".."8").
func selectEffort(m doubaoModel, requested string) (string, int, error) {
	req := strings.ToLower(strings.TrimSpace(requested))
	if req == "" {
		eff := m.DefaultEffort
		if eff == "" {
			return "", 0, nil
		}
		return eff, m.Levels[eff], nil
	}
	if lv, err := strconv.Atoi(req); err == nil {
		if mapped, ok := effortByLevel[lv]; ok {
			req = mapped
		}
	}
	if lv, ok := m.Levels[req]; ok {
		return req, lv, nil
	}
	// If the model has effort levels but the client asked for a standard OpenAI
	// tier not listed (e.g. "medium" on a model with low/high/max), fall back to
	// default rather than rejecting unless explicitly unknown.
	if len(m.Levels) == 0 {
		return "", 0, nil
	}
	return "", 0, fmt.Errorf("model %s does not support reasoning_effort %q (available: %s)",
		m.ID, requested, strings.Join(m.EffortOrder, ", "))
}
