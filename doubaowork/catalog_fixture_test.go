package main

import "strconv"

type doubaoModelSeed struct {
	Key          string
	Name         string
	ItemID       int
	Context      int64
	Levels       []int
	DefaultLevel int
	Tag          string
}

// OMC model fixtures: deliberately test-only.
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
