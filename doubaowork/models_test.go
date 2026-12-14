package main

import (
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func TestParseBriefListModelsAndUpgradeSkip(t *testing.T) {
	sample := []byte(`{
		"code": 0,
		"data": {
			"entry_list": [
				{
					"action_type": 11,
					"action_bar_key": "coco_deep_thinking",
					"active_switch_conf": {
						"menu_conf_v2": {
							"mode_list": {
								"item_list": [
									{
										"mode_id": 3,
										"agent_mode": 1,
										"default_conversation_mode": "office",
										"model_list": {
											"item_list": [
												{
													"model_item_key": "9",
													"name": "自动",
													"item_id": 9,
													"conversation_mode_list": ["office", "creation"],
													"model_extra_params": {"total_window_size": "256000"},
													"reasoning_effort_config": {"default_level": 4, "option_list": [{"level": 3}, {"level": 4}, {"level": 5}]},
													"tag_list": [{"text": "小额免费", "type": 6}]
												},
												{
													"model_item_key": "5",
													"name": "豆包 2.1 Pro",
													"item_id": 5,
													"subscribe_config": {"need_upgrade": true},
													"conversation_mode_list": ["office"]
												},
												{
													"model_item_key": "person-glm-5-4",
													"name": "GLM 5.4",
													"item_id": 10001,
													"conversation_mode_list": ["office"],
													"model_extra_params": {"memory_profile": "300k_230", "total_window_size": "300000"},
													"reasoning_effort_config": {"default_level": 5, "option_list": [{"level": 3}, {"level": 5}, {"level": 7}]},
													"tag_list": [{"text": "新上线 0.80x", "type": 6}]
												},
												{
													"model_item_key": "4",
													"name": "豆包 2.1 Turbo",
													"item_id": 4,
													"conversation_mode_list": ["office"],
													"model_extra_params": {"total_window_size": "256000"},
													"reasoning_effort_config": {"default_level": 5, "option_list": [{"level": 3}, {"level": 4}, {"level": 5}]}
												}
											]
										}
									}
								]
							}
						}
					}
				}
			]
		}
	}`)
	models := parseBriefListModels(sample)
	if len(models) != 3 {
		t.Fatalf("got %d models, want 3: %#v", len(models), models)
	}
	if models[0].ID != "doubao-auto" || models[1].ID != "doubao-glm-5-4" || models[2].ID != "doubao-2.1-turbo" {
		t.Fatalf("unexpected model IDs: %s, %s, %s", models[0].ID, models[1].ID, models[2].ID)
	}
	if models[1].Context != 300_000 || models[1].DefaultEffort != "high" || models[1].Levels["max"] != 7 {
		t.Fatalf("unexpected GLM 5.4 model: %#v", models[1])
	}
}

func TestWorkCatalogDoesNotSelectChat(t *testing.T) {
	var catalog menuConfV2
	mode := briefModeItem{AgentMode: 1, ModeID: []byte(`1`)}
	mode.ModelList.ItemList = []briefModelItem{{ModelItemKey: "9"}}
	catalog.ModeList.ItemList = []briefModeItem{mode}
	if len(parseMenuConfV2(catalog)) != 0 {
		t.Fatal("accepted unnamed mode based on agent alone")
	}
	mode.ModeID = []byte(`"3"`)
	chat := mode
	chat.AgentMode, chat.DefaultConversationMode = 2, "office"
	catalog.ModeList.ItemList = []briefModeItem{chat}
	if len(parseMenuConfV2(catalog)) != 0 {
		t.Fatal("accepted chat agent under office label")
	}
	catalog.ModeList.ItemList = append(catalog.ModeList.ItemList, mode)
	if got := parseMenuConfV2(catalog); len(got) != 1 || got[0].ModeID != "3" || got[0].AgentMode != 1 {
		t.Fatal("missed legacy Work catalog")
	}
	mode.ModelList.ItemList[0].AgentMode = &chat.AgentMode
	if len(parseMenuConfV2(catalog)) != 0 {
		t.Fatal("accepted chat-only item in Work catalog")
	}
}

func TestParseSSRModelsFallback(t *testing.T) {
	html := `<html><script>window.__DATA__ = {"modeSelectData": {"menuConfV2": {"mode_list": {"item_list": [{"mode_id": "3", "agent_mode": 1, "default_conversation_mode": "office", "model_list": {"item_list": [{"model_item_key": "person-qwen4-max", "name": "Qwen 4 Max", "item_id": 10001, "conversation_mode_list": ["office"], "model_extra_params": {"total_window_size": "300000"}, "reasoning_effort_config": {"default_level": 5, "option_list": [{"level": 3}, {"level": 5}, {"level": 6}]}}]}}]}}}};</script></html>`
	models := parseSSRModels(html)
	if len(models) != 1 || models[0].ID != "doubao-qwen4-max" {
		t.Fatalf("SSR models = %#v", models)
	}
}

func TestModelLookupExcludeAndEffort(t *testing.T) {
	t.Cleanup(func() {
		clearModelCache()
		_ = configure(nil)
	})
	clearModelCache()
	c := testCredential()
	failSender := fakeSender(func(pluginapi.HTTPRequest) (pluginapi.HTTPResponse, error) {
		return pluginapi.HTTPResponse{StatusCode: 500}, nil
	})
	if err := configure([]byte("exclude_models:\n  - doubao-auto\n")); err != nil {
		t.Fatal(err)
	}
	if len(fetchModels(failSender, c)) != 0 {
		t.Fatal("advertised unobserved catalog")
	}
	storeList(c.UID, fallbackModels())
	list := fetchModels(failSender, c)
	for _, m := range list {
		if m.ID == "doubao-auto" {
			t.Fatal("excluded model doubao-auto still returned")
		}
	}
	m, ok := findModel(failSender, c, "doubaowork/doubao-glm-5-4")
	if !ok || m.Key != "person-glm-5-4" {
		t.Fatalf("findModel prefixed = %v, %#v", ok, m)
	}
	m2, ok2 := findModel(failSender, c, "person-deepseek-v4-1-flash-261017")
	if !ok2 || m2.ID != "doubao-deepseek-v4-1-flash" {
		t.Fatalf("findModel by key = %v, %#v", ok2, m2)
	}
	eff, lv, err := selectEffort(m, "7")
	if err != nil || eff != "max" || lv != 7 {
		t.Fatalf("selectEffort(7) = %s, %d, %v", eff, lv, err)
	}
	if _, _, err := selectEffort(m, "medium"); err == nil {
		t.Fatal("expected unsupported effort error for GLM 5.4 medium")
	}
}
