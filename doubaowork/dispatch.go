package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

var pluginVersion = descriptorVersion()

type rpcAuthStart struct {
	pluginapi.AuthLoginStartRequest
	CallbackID string `json:"host_callback_id"`
}

type rpcAuthPoll struct {
	pluginapi.AuthLoginPollRequest
	CallbackID string `json:"host_callback_id"`
}

type rpcAuthRefresh struct {
	pluginapi.AuthRefreshRequest
	CallbackID string `json:"host_callback_id"`
}

type rpcModel struct {
	pluginapi.AuthModelRequest
	CallbackID string `json:"host_callback_id"`
}

type rpcQuota struct {
	pluginapi.QuotaFetchRequest
	CallbackID string `json:"host_callback_id"`
}

type rpcManagement struct {
	pluginapi.ManagementRequest
	CallbackID string `json:"host_callback_id"`
}

type rpcExecution struct {
	pluginapi.ExecutorRequest
	CallbackID string `json:"host_callback_id"`
	StreamID   string `json:"stream_id"`
}

func unmarshal(raw []byte, out any) error {
	if len(raw) == 0 {
		raw = []byte("{}")
	}
	if json.Unmarshal(raw, out) != nil {
		return pluginabi.NewError("invalid_request", "invalid plugin request", 400)
	}
	return nil
}

// authEntries publishes the single Doubao Work sign-in entry.
func authEntries() []pluginapi.AuthProviderEntry {
	return []pluginapi.AuthProviderEntry{
		{
			Identifier: credentialProvider,
			Name:       "Doubao Work",
			Logo:       resourceAssetURL(doubaoWorkMark),
		},
	}
}

func registration() any {
	return map[string]any{
		"schema_version": pluginabi.SchemaVersion,
		"metadata": pluginapi.Metadata{
			Name:             "Doubao Work",
			Version:          pluginVersion,
			Author:           "bfSan (OMC compatibility: Nolan Teh)",
			GitHubRepository: "https://github.com/bfSan/doubaowork-cpa-plugin",
			Logo:             resourceAssetURL(pluginLogo),
			ConfigFields: []pluginapi.ConfigField{
				{Name: "state_dir", Type: pluginapi.ConfigFieldTypeString, Default: "", Description: "Absolute path to a private 0700 directory for settings, receipts and optional conversation state."},
				{Name: "persist_conversations", Type: pluginapi.ConfigFieldTypeBoolean, Default: false, Description: "Resume opt-in Work chats across restarts for 7 days of inactivity. Requires an existing private state_dir."},
				{Name: "native_tools", Type: pluginapi.ConfigFieldTypeBoolean, Default: false, Description: "Enable native Doubao Work runtime_type=2 connector tool calling and agents_md instructions for coding agents (e.g. DSH)."},
				{Name: "bridge_connector_name", Type: pluginapi.ConfigFieldTypeString, Default: defaultBridgeName, Description: "Personal placeholder connector name used to route native tool calls (auto-discovered or created once)."},
				{Name: "bridge_connector_id", Type: pluginapi.ConfigFieldTypeString, Default: "", Description: "Optional explicit personal connector ID; leave empty to auto-discover by bridge_connector_name."},
				{Name: "tool_turn_timeout_sec", Type: pluginapi.ConfigFieldTypeInteger, Default: defaultToolTurnTimeout, Description: "Maximum seconds a paused native tool turn waits for caller tool_result submission (15-600)."},
				{Name: "read_only", Type: pluginapi.ConfigFieldTypeBoolean, Default: false, Description: "Allow metadata queries only. Disable generation, sign-in, imports, background tasks and credential changes."},
				{Name: "max_prompt_kib", Type: pluginapi.ConfigFieldTypeInteger, Default: defaultPromptKiB, Description: "Serialized prompt limit in KiB, including tools (1-2048). Does not change the model context window."},
				{
					Name:        "max_concurrency",
					Type:        pluginapi.ConfigFieldTypeInteger,
					Default:     1,
					Description: "Maximum simultaneous chat requests per credential (1-10, default 1). Keeping 1 avoids Doubao risk-control challenges.",
				},
				{
					Name:        "client_version",
					Type:        pluginapi.ConfigFieldTypeString,
					Default:     defaultClientVersion,
					Description: "Doubao CLI build version announced to Passport and the model-catalog endpoint (default 2.38.4).",
				},
				{
					Name:        "public_base_url",
					Type:        pluginapi.ConfigFieldTypeString,
					Default:     "",
					Description: "Optional http(s) base URL or root-relative prefix (for example /api/v1/plugin-host or https://cpa.example.com/cpa) prepended to the QR sign-in path. Leave empty to emit a relative /v0/resource/plugins/... URL that inherits the browser origin.",
				},
				{
					Name:        "exclude_models",
					Type:        pluginapi.ConfigFieldTypeArray,
					Default:     []string{},
					Description: "Optional list of model IDs or upstream model keys to hide from model discovery.",
				},
			},
		},
		"capabilities": map[string]any{
			"auth_provider":           true,
			"model_provider":          true,
			"executor":                true,
			"executor_model_scope":    "oauth",
			"executor_input_formats":  []string{"openai"},
			"executor_output_formats": []string{"openai"},
			"quota_provider":          true,
			"management_api":          true,
		},
	}
}

func handleMethod(method string, raw []byte) (any, error) {
	switch method {
	case "plugin.register", "plugin.reconfigure":
		var r struct {
			ConfigYAML []byte `json:"config_yaml"`
		}
		if err := unmarshal(raw, &r); err != nil {
			return nil, err
		}
		stopWorker()
		if err := configure(r.ConfigYAML); err != nil {
			if method == "plugin.reconfigure" {
				startWorker()
			}
			return nil, pluginabi.NewError("invalid_config", err.Error(), 400)
		}
		startWorker()
		return registration(), nil
	case "plugin.quiesce", "plugin.shutdown":
		stopWorker()
		closeAllNativeSessions()
		if method == "plugin.shutdown" {
			forgetConversations("")
		}
		closeAllFlows()
		return map[string]any{}, nil
	case "auth.identifier":
		return map[string]any{
			"identifier":           credentialProvider,
			"identifiers":          []string{credentialProvider},
			"credential_providers": []string{credentialProvider},
			"entries":              authEntries(),
		}, nil
	case "executor.identifier", "quota.identifier":
		return map[string]string{"identifier": credentialProvider}, nil
	case "auth.parse":
		var r pluginapi.AuthParseRequest
		if err := unmarshal(raw, &r); err != nil {
			return nil, err
		}
		setAuthDir(r.Host.AuthDir)
		return parseAuth(r), nil
	case "auth.login.start":
		if getConfig().ReadOnly {
			return nil, pluginabi.NewError("read_only", "credential changes disabled", 403)
		}
		var r rpcAuthStart
		if err := unmarshal(raw, &r); err != nil {
			return nil, err
		}
		setAuthDir(r.Host.AuthDir)
		v, err := startLogin(r.AuthLoginStartRequest, cpaSender{callbackID: r.CallbackID})
		if err != nil {
			var p *pluginabi.Error
			if errors.As(err, &p) {
				return nil, p
			}
			return nil, pluginabi.NewError("auth_error", err.Error(), 502)
		}
		return v, nil
	case "auth.login.poll":
		if getConfig().ReadOnly {
			return nil, pluginabi.NewError("read_only", "credential changes disabled", 403)
		}
		var r rpcAuthPoll
		if err := unmarshal(raw, &r); err != nil {
			return nil, err
		}
		setAuthDir(r.Host.AuthDir)
		v, err := pollLogin(r.AuthLoginPollRequest, cpaSender{callbackID: r.CallbackID})
		if err != nil {
			var p *pluginabi.Error
			if errors.As(err, &p) {
				return nil, p
			}
			return nil, pluginabi.NewError("auth_error", err.Error(), 400)
		}
		if v.Status == pluginapi.AuthLoginStatusSuccess {
			auth, e := hostControl(r.CallbackID).mergeLogin(v.Auth)
			if e != nil {
				return nil, pluginabi.NewError("merge_failed", "cannot preserve existing credential", 409)
			}
			v.Auth = auth
			c, err := readCredential(auth.StorageJSON)
			if err != nil || restoredLogin(c.UID) != nil {
				return nil, storageFailure()
			}
		}
		return v, nil
	case "auth.refresh":
		if getConfig().ReadOnly {
			return nil, pluginabi.NewError("read_only", "credential changes disabled", 403)
		}
		var r rpcAuthRefresh
		if err := unmarshal(raw, &r); err != nil {
			return nil, err
		}
		setAuthDir(r.Host.AuthDir)
		v, err := refreshCredential(r.AuthRefreshRequest, cpaSender{callbackID: r.CallbackID})
		if err != nil {
			var expired *expiredError
			if errors.As(err, &expired) {
				return nil, pluginabi.NewError("reauth_required", err.Error(), 401)
			}
			var f *upstreamFailure
			if errors.As(err, &f) {
				return nil, decisionError(f)
			}
			var e *pluginabi.Error
			if errors.As(err, &e) {
				return nil, e
			}
			return nil, pluginabi.NewError("refresh_error", "Doubao Work credential refresh failed", 503)
		}
		return v, nil
	case "management.register":
		return map[string]any{"routes": managementRoutes(), "resources": []map[string]any{
			{"path": "/panel", "menu": "Doubao Work", "description": "账号、额度、模型与签到"},
			{"path": "/" + pluginLogo, "menu": "", "description": "Plugin sticker mark: the plugin's face in a store."},
			{"path": "/" + doubaoWorkMark, "menu": "", "description": "Doubao Work provider mark for the sign-in entry."},
			{"path": "/omc.json", "menu": "", "description": "Public, optional OMC plugin declaration."},
			{"path": "/login", "menu": "", "description": "Embedded QR sign-in page for Doubao Work (works behind domains, IPs, reverse proxies, and OMC plugin-host)."},
			{"path": "/qr", "menu": "", "description": "Passive QR sign-in page for an active Doubao Work login flow."},
			{"path": "/qr-image", "menu": "", "description": "Passive PNG QR code image for an active Doubao Work login flow."},
			{"path": "/qr-status", "menu": "", "description": "Passive status JSON for an active Doubao Work login flow."},
		}}, nil
	case "management.handle":
		var r rpcManagement
		if err := unmarshal(raw, &r); err != nil {
			return nil, err
		}
		if strings.HasPrefix(r.Path, managementRoot) {
			return hostControl(r.CallbackID).manage(r.ManagementRequest), nil
		}
		return handleManagementResource(r.ManagementRequest)
	case "model.static":
		return staticModels(), nil
	case "model.for_auth":
		var r rpcModel
		if err := unmarshal(raw, &r); err != nil {
			return nil, err
		}
		setAuthDir(r.Host.AuthDir)
		v, err := modelsForAuth(r.AuthModelRequest, cpaSender{callbackID: r.CallbackID})
		if err != nil {
			return nil, pluginabi.NewError("model_error", err.Error(), 502)
		}
		return v, nil
	case "quota.describe":
		return quotaDescription(), nil
	case "quota.fetch":
		var r rpcQuota
		if err := unmarshal(raw, &r); err != nil {
			return nil, err
		}
		setAuthDir(r.Host.AuthDir)
		return quotaFetch(r.QuotaFetchRequest, cpaSender{callbackID: r.CallbackID})
	case "quota.reset":
		return quotaReset(), nil
	case "executor.execute":
		var r rpcExecution
		if err := unmarshal(raw, &r); err != nil {
			return nil, err
		}
		return execute(r.ExecutorRequest, cpaSender{callbackID: r.CallbackID})
	case "executor.execute_stream":
		var r rpcExecution
		if err := unmarshal(raw, &r); err != nil {
			return nil, err
		}
		return executeStream(r.ExecutorRequest, r.CallbackID, r.StreamID, cpaSender{callbackID: r.CallbackID})
	case "executor.count_tokens":
		return countTokens()
	case "executor.http_request":
		return nil, pluginabi.NewError("not_supported", "unsupported executor HTTP request", http.StatusNotImplemented)
	default:
		return nil, pluginabi.NewError("unknown_method", "unknown plugin method", http.StatusNotImplemented)
	}
}

// setAuthDir records where CPA keeps auth material for the login state key.
var authDirState struct {
	sync.RWMutex
	dir string
}

func setAuthDir(dir string) {
	if dir == "" {
		return
	}
	authDirState.Lock()
	authDirState.dir = dir
	authDirState.Unlock()
}

func knownAuthDir() string {
	authDirState.RLock()
	defer authDirState.RUnlock()
	return authDirState.dir
}
