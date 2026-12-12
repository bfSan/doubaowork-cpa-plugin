package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"sort"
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

type doubaoModelSeed struct {
	Key          string
	Name         string
	ItemID       int
	Context      int64
	Levels       []int
	DefaultLevel int
	Tag          string
}

// baselineCatalogue reflects the live office model roster verified on
// Doubao Work (2026-11). Live discovery from brief_list (CLI aid=1072024)
// takes precedence and merges any newly added or upgraded account models.
var baselineCatalogue = []doubaoModelSeed{
	{Key: "9", Name: "自动", ItemID: 9, Context: 256_000, Levels: []int{3, 4, 5}, DefaultLevel: 4, Tag: "小额免费"},
	{Key: "seed-lite-7b", Name: "豆包 2.1 Lite", ItemID: 10001, Context: 256_000, Levels: []int{3, 4, 5}, DefaultLevel: 4, Tag: "限时优惠 0.01x"},
	{Key: "4", Name: "豆包 2.1 Turbo", ItemID: 4, Context: 256_000, Levels: []int{3, 4, 5}, DefaultLevel: 5},
	{Key: "person-deepseek-v4-1-flash-261017", Name: "DeepSeek V4.1 Flash", ItemID: 10001, Context: 300_000, Levels: []int{3, 4, 5, 6, 7}, DefaultLevel: 5, Tag: "限时优惠 0.01x"},
	{Key: "person-glm-5-4", Name: "GLM 5.4", ItemID: 10001, Context: 300_000, Levels: []int{3, 5, 7}, DefaultLevel: 5, Tag: "0.80x"},
	{Key: "person-qwen4-max", Name: "Qwen 4 Max", ItemID: 10001, Context: 300_000, Levels: []int{3, 5, 6}, DefaultLevel: 5, Tag: "0.47x"},
	{Key: "person-kimi-k3-1-pro-261111", Name: "Kimi K3.1 Pro", ItemID: 10001, Context: 300_000, Levels: []int{3, 4, 5, 6, 7}, DefaultLevel: 5, Tag: "0.95x"},
	{Key: "person-kimi-k3-1-pro-highspeed-261111", Name: "Kimi K3.1 Pro 高速", ItemID: 10001, Context: 300_000, Levels: []int{3, 4, 5, 6, 7}, DefaultLevel: 5, Tag: "1.44x"},
	{Key: "person-kimi-k3-261111", Name: "Kimi K3", ItemID: 10001, Context: 300_000, Levels: []int{3, 4, 5, 6, 7}, DefaultLevel: 5, Tag: "1.48x"},
	{Key: "person-glm-5-3-261111", Name: "GLM 5.3", ItemID: 10001, Context: 300_000, Levels: []int{3, 5, 7}, DefaultLevel: 5, Tag: "0.80x"},
	{Key: "person-glm-5-3-flash-261111", Name: "GLM 5.3 Flash", ItemID: 10001, Context: 300_000, Levels: []int{3, 5, 7}, DefaultLevel: 5, Tag: "0.08x"},
	{Key: "person-deepseek-v4-pro-ga-260813", Name: "DeepSeek V4 Pro", ItemID: 10001, Context: 300_000, Levels: []int{3, 4, 5, 6, 7}, DefaultLevel: 5, Tag: "0.46x"},
	{Key: "person-qwen3-8-max", Name: "Qwen 3.8 Max", ItemID: 10001, Context: 300_000, Levels: []int{3, 5, 6}, DefaultLevel: 5, Tag: "0.74x"},
	{Key: "person-qwen3-8-flash", Name: "Qwen 3.8 Flash", ItemID: 10001, Context: 300_000, Levels: []int{3, 5, 6}, DefaultLevel: 5, Tag: "0.05x"},
	{Key: "person-mimo-v2-6-pro", Name: "MiMo V2.6 Pro", ItemID: 10001, Context: 300_000, Levels: []int{3, 4, 5}, DefaultLevel: 5, Tag: "0.07x"},
	{Key: "person-mimo-v2-6-flash", Name: "MiMo V2.6 Flash", ItemID: 10001, Context: 300_000, Levels: []int{3, 4, 5}, DefaultLevel: 5, Tag: "0.03x"},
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

func seedToModel(s doubaoModelSeed) doubaoModel {
	levels := map[string]int{}
	order := make([]string, 0, len(s.Levels))
	for _, lv := range s.Levels {
		if name, ok := effortByLevel[lv]; ok {
			if _, exists := levels[name]; !exists {
				levels[name] = lv
				order = append(order, name)
			}
		}
	}
	def := effortByLevel[s.DefaultLevel]
	if def == "" || levels[def] == 0 {
		if len(order) > 0 {
			def = order[0]
		}
	}
	extra := map[string]any{
		"total_window_size": strconv.FormatInt(s.Context, 10),
	}
	if s.Context >= 300_000 {
		extra["memory_profile"] = "300k_230"
	} else {
		extra["memory_profile"] = "256k"
	}
	return doubaoModel{
		ID:            modelIDPrefix + slugifyModel(s.Name, s.Key),
		Name:          s.Name,
		Key:           s.Key,
		ItemID:        s.ItemID,
		ModeID:        defaultModeID,
		AgentMode:     defaultAgentMd,
		Context:       s.Context,
		ExtraParams:   extra,
		Levels:        levels,
		EffortOrder:   order,
		DefaultEffort: def,
		Tag:           s.Tag,
	}
}

func fallbackModels() []doubaoModel {
	out := make([]doubaoModel, 0, len(baselineCatalogue))
	for _, seed := range baselineCatalogue {
		out = append(out, seedToModel(seed))
	}
	return filterExcludedModels(out)
}

type briefModelItem struct {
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
			if m.AgentMode == 1 && len(m.ModelList.ItemList) > 0 {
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
	seen := map[string]struct{}{}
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
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}

		agentMode := modeAgent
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
	at     time.Time
	models []doubaoModel
}

var (
	modelCacheMu sync.Mutex
	modelCache   = map[string]cachedModels{}
)

func cachedList(uid string) ([]doubaoModel, bool) {
	modelCacheMu.Lock()
	defer modelCacheMu.Unlock()
	entry, ok := modelCache[uid]
	if !ok || nowFunc().Sub(entry.at) > modelCacheTTL {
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

// fetchModels returns the account's live office models, cached per UID for 5
// minutes, falling back to the shipped baseline if Doubao is unreachable.
func fetchModels(sender httpSender, c credential) []doubaoModel {
	if cached, ok := cachedList(c.UID); ok {
		return filterExcludedModels(cached)
	}
	live, err := liveModels(sender, c)
	if err != nil || len(live) == 0 {
		return fallbackModels()
	}
	storeList(c.UID, live)
	return filterExcludedModels(live)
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
		if models := parseBriefListModels(resp.Body); len(models) > 0 {
			return models, nil
		}
	}
	// Secondary fallback: parse SSR modeSelectData from /chat and union with baseline
	// (Feishu free accounts sometimes receive a shorter SSR menu).
	chatURL := webHost + chatPagePath
	resp2, err2 := sender.Do(pluginapi.HTTPRequest{
		Method:  "GET",
		URL:     chatURL,
		Headers: c.webHeaders(chatURL, map[string]string{"Accept": "text/html,application/xhtml+xml"}, now),
	})
	if err2 == nil && resp2.StatusCode == http.StatusOK {
		if ssr := parseSSRModels(string(resp2.Body)); len(ssr) > 0 {
			return mergeWithBaseline(ssr), nil
		}
	}
	return nil, errors.New("Doubao Work model catalog unavailable")
}

func mergeWithBaseline(live []doubaoModel) []doubaoModel {
	out := make([]doubaoModel, 0, len(live)+len(baselineCatalogue))
	seen := make(map[string]struct{}, len(live)+len(baselineCatalogue))
	for _, m := range live {
		if _, dup := seen[m.ID]; dup {
			continue
		}
		seen[m.ID] = struct{}{}
		out = append(out, m)
	}
	for _, seed := range baselineCatalogue {
		m := seedToModel(seed)
		if _, dup := seen[m.ID]; dup {
			continue
		}
		seen[m.ID] = struct{}{}
		out = append(out, m)
	}
	return out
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
	return modelResponse(fallbackModels())
}

func modelsForAuth(req pluginapi.AuthModelRequest, sender httpSender) (pluginapi.ModelResponse, error) {
	c, err := readCredential(req.StorageJSON)
	if err != nil {
		return pluginapi.ModelResponse{}, err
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
	for _, m := range fallbackModels() {
		if matchesModel(m, want) {
			return m, true
		}
	}
	return doubaoModel{}, false
}

func unknownModelMessage(sender httpSender, c credential, model string) string {
	models := fetchModels(sender, c)
	ids := make([]string, 0, len(models))
	for _, m := range models {
		ids = append(ids, m.ID)
	}
	sort.Strings(ids)
	msg := fmt.Sprintf("model %q is not available from Doubao Work now", model)
	if len(ids) > 0 {
		msg += "; models: " + strings.Join(ids, ", ")
	}
	return msg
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
