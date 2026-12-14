package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestRegistrationContract(t *testing.T) {
	reg, ok := registration().(map[string]any)
	if !ok {
		t.Fatal("registration is not a map")
	}
	raw, _ := json.Marshal(reg["metadata"])
	var metadata map[string]any
	if err := json.Unmarshal(raw, &metadata); err != nil {
		t.Fatal(err)
	}
	if metadata["Name"] != "Doubao Work" {
		t.Fatalf("name = %v", metadata["Name"])
	}
	if metadata["Version"] != pluginVersion {
		t.Fatalf("version = %v, want %v", metadata["Version"], pluginVersion)
	}
	if metadata["GitHubRepository"] != "https://github.com/bfSan/doubaowork-cpa-plugin" {
		t.Fatalf("repository = %v", metadata["GitHubRepository"])
	}
	if metadata["Logo"] != publicAssetBaseURL+pluginLogo {
		t.Fatalf("logo = %v", metadata["Logo"])
	}
	caps := reg["capabilities"].(map[string]any)
	for _, key := range []string{"auth_provider", "model_provider", "executor", "quota_provider", "management_api"} {
		if caps[key] != true {
			t.Fatalf("capability %s missing", key)
		}
	}
	entries := authEntries()
	if len(entries) != 1 || entries[0].Identifier != credentialProvider {
		t.Fatalf("entries = %#v", entries)
	}
	if entries[0].Name != "Doubao Work" || entries[0].Logo != publicAssetBaseURL+doubaoWorkMark {
		t.Fatalf("entry = %#v", entries[0])
	}
}

func TestDescriptorMatchesVersion(t *testing.T) {
	var doc struct {
		SchemaVersion int    `json:"schema_version"`
		PluginID      string `json:"plugin_id"`
		PluginVersion string `json:"plugin_version"`
		I18n          struct {
			Description map[string]string `json:"description"`
		} `json:"i18n"`
	}
	if err := json.Unmarshal([]byte(omcDescriptorJSON), &doc); err != nil {
		t.Fatal(err)
	}
	if doc.SchemaVersion != 1 || doc.PluginID != pluginStoreID || doc.PluginVersion != pluginVersion {
		t.Fatalf("descriptor = %#v", doc)
	}
	for _, lang := range []string{"zh", "en", "zh-Hant", "ms"} {
		if doc.I18n.Description[lang] == "" {
			t.Fatalf("missing description locale %s", lang)
		}
	}
}

func TestConfigDefaultsAndValidation(t *testing.T) {
	t.Cleanup(func() { _ = configure(nil) })
	if err := configure(nil); err != nil {
		t.Fatal(err)
	}
	cfg := getConfig()
	if cfg.MaxConcurrency != 1 || cfg.MaxPromptKiB != 224 || cfg.ClientVersion != defaultClientVersion || cfg.PublicBaseURL != "" || len(cfg.ExcludeModels) != 0 {
		t.Fatalf("defaults = %#v", cfg)
	}
	for _, bad := range []string{
		"max_concurrency: 0",
		"max_concurrency: 11",
		"max_prompt_kib: 0",
		"max_prompt_kib: 2049",
		"client_version: 'bad version'",
		"public_base_url: ftp://example.com",
		"public_base_url: https://example.com/?a=1",
		"public_base_url: https://example.com/#frag",
		"public_base_url: https://user:pass@example.com",
		"public_base_url: //evil.example.com",
		"public_base_url: /../secret",
		"public_base_url: /api//v1",
		"public_base_url: /api/v1?x=1",
		"public_base_url: cpa.example.com",
		"public_base_url: javascript:alert(1)",
	} {
		if err := configure([]byte(bad)); err == nil {
			t.Fatalf("accepted invalid config %q", bad)
		}
	}
	for _, tc := range []struct {
		raw  string
		want string
	}{
		{"public_base_url: /api/v1/plugin-host\n", "/api/v1/plugin-host"},
		{"public_base_url: /omc/api/v1/plugin-host/\n", "/omc/api/v1/plugin-host"},
		{"public_base_url: /\n", ""},
		{"public_base_url: https://omc.example.com/api/v1/plugin-host/\n", "https://omc.example.com/api/v1/plugin-host"},
	} {
		if err := configure([]byte(tc.raw)); err != nil {
			t.Fatalf("configure(%q) error: %v", tc.raw, err)
		}
		if got := getConfig().PublicBaseURL; got != tc.want {
			t.Fatalf("configure(%q) PublicBaseURL = %q, want %q", tc.raw, got, tc.want)
		}
	}
	valid := "max_concurrency: 3\nclient_version: 2.39.0\npublic_base_url: https://omc.example.com/api/v1/plugin-host/\nexclude_models:\n  - doubao-auto\n"
	if err := configure([]byte(valid)); err != nil {
		t.Fatal(err)
	}
	cfg = getConfig()
	if cfg.MaxConcurrency != 3 || cfg.ClientVersion != "2.39.0" || cfg.PublicBaseURL != "https://omc.example.com/api/v1/plugin-host" || len(cfg.ExcludeModels) != 1 || cfg.ExcludeModels[0] != "doubao-auto" {
		t.Fatalf("configured = %#v", cfg)
	}
}

func TestEmbeddedAssetsMatchPublished(t *testing.T) {
	for _, name := range []string{pluginLogo, doubaoWorkMark} {
		published, err := os.ReadFile(filepath.Join("..", "assets", name))
		if err != nil {
			t.Fatal(err)
		}
		embedded, err := os.ReadFile(filepath.Join("assets", name))
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(published, embedded) {
			t.Fatalf("%s differs between assets/ and go/assets/", name)
		}
	}
}
