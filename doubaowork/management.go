package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"path/filepath"
	"regexp"
	"strings"
	"sync"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

const managementRoot = "/v0/management/plugins/doubaowork/"

var managementMethods = map[string]string{"snapshot": "GET", "settings": "POST", "import": "POST", "status": "POST", "usage": "POST", "catalog": "POST", "checkin": "POST"}

func managementRoutes() []map[string]string {
	var routes []map[string]string
	for _, k := range []string{"snapshot", "settings", "import", "status", "usage", "catalog", "checkin"} {
		routes = append(routes, map[string]string{"method": managementMethods[k], "path": managementRoot + k})
	}
	return routes
}

type rpcCall func(string, any, any) error
type control struct {
	call   rpcCall
	sender httpSender
}

func hostControl(id string) control { return control{hostRPC, cpaSender{callbackID: id}} }

type localAccount struct {
	entry pluginapi.HostAuthFileEntry
	raw   []byte
	c     credential
}

func (a localAccount) key() string { return accountKey(a.c.UID) }
func (a localAccount) disabled() bool {
	return a.entry.Disabled || a.entry.Status == "disabled" || disabledJSON(a.raw)
}
func disabledJSON(raw []byte) bool {
	var f struct {
		Disabled any `json:"disabled"`
	}
	if json.Unmarshal(raw, &f) != nil {
		return true
	}
	switch f.Disabled {
	case nil, false, "false", float64(0), "0":
		return false
	}
	return true
}
func (ctl control) entries() ([]pluginapi.HostAuthFileEntry, error) {
	var list struct {
		Files []pluginapi.HostAuthFileEntry `json:"files"`
	}
	if err := ctl.call("host.auth.list", struct{}{}, &list); err != nil {
		return nil, err
	}
	return list.Files, nil
}
func (ctl control) vacant(name string) error {
	entries, err := ctl.entries()
	if err != nil {
		return err
	}
	for _, e := range entries {
		if strings.EqualFold(filepath.Base(e.Name), name) {
			return errors.New("credential filename occupied")
		}
	}
	return nil
}
func (ctl control) accounts() ([]localAccount, error) {
	files, err := ctl.entries()
	if err != nil {
		return nil, err
	}
	var accounts []localAccount
	seen := make(map[string]bool)
	for _, e := range files {
		if !strings.EqualFold(firstNonEmpty(e.Provider, e.Type), credentialProvider) || e.RuntimeOnly || e.AuthIndex == "" || e.Name == "" || filepath.Base(e.Name) != e.Name || !strings.HasSuffix(e.Name, ".json") {
			continue
		}
		var f struct {
			Name string          `json:"name"`
			JSON json.RawMessage `json:"json"`
		}
		if err := ctl.call("host.auth.get", map[string]string{"auth_index": e.AuthIndex}, &f); err != nil {
			return nil, err
		}
		c, err := readCredential(f.JSON)
		if err != nil || c.Type != credentialProvider || f.Name != e.Name {
			return nil, errors.New("credential identity not confirmed")
		}
		if seen[c.UID] {
			return nil, errors.New("conflicting account records")
		}
		seen[c.UID] = true
		accounts = append(accounts, localAccount{e, f.JSON, c})
	}
	return accounts, nil
}
func (ctl control) save(name string, raw []byte) error {
	if filepath.Base(name) != name || strings.ContainsAny(name, "\\/") || !strings.HasSuffix(name, ".json") {
		return errors.New("invalid auth name")
	}
	return ctl.call("host.auth.save", map[string]any{"name": name, "json": json.RawMessage(raw)}, nil)
}

var writes sync.Mutex

func (ctl control) mergeLogin(auth pluginapi.AuthData) (pluginapi.AuthData, error) {
	writes.Lock()
	defer writes.Unlock()
	old, err := ctl.accounts()
	if err != nil {
		return pluginapi.AuthData{}, err
	}
	c, err := readCredential(auth.StorageJSON)
	if err != nil {
		return pluginapi.AuthData{}, err
	}
	for _, a := range old {
		if a.c.UID != c.UID {
			continue
		}
		auth = buildRefreshResponse(pluginapi.AuthRefreshRequest{AuthID: a.entry.Name, StorageJSON: a.raw}, c).Auth
		auth.FileName = a.entry.Name
		auth.Disabled = a.disabled()
		if auth.Disabled {
			auth.Metadata["disabled"] = true
		}
		return auth, nil
	}
	if err := ctl.vacant(auth.FileName); err != nil {
		return pluginapi.AuthData{}, err
	}
	return auth, nil
}
func (ctl control) importNew(records []json.RawMessage) (int, int, error) {
	if len(records) < 1 || len(records) > 40 {
		return 0, 0, errors.New("invalid import size")
	}
	writes.Lock()
	defer writes.Unlock()
	old, err := ctl.accounts()
	if err != nil {
		return 0, 0, err
	}
	seen := map[string]bool{}
	for _, a := range old {
		seen[a.c.UID] = true
	}
	var fresh []pluginapi.AuthData
	for _, raw := range records {
		c, err := readCredential(raw)
		if err != nil || c.Type != credentialProvider || c.UID != strings.TrimSpace(c.UID) || len(c.UID) > 128 {
			return 0, 0, errors.New("invalid credential")
		}
		if seen[c.UID] {
			continue
		}
		seen[c.UID] = true
		// Imported objects cannot specify arbitrary host routing or proxy fields.
		item := authFor(c)
		if disabledJSON(raw) {
			var v map[string]json.RawMessage
			_ = json.Unmarshal(item.StorageJSON, &v)
			v["disabled"] = json.RawMessage("true")
			item.StorageJSON, _ = json.Marshal(v)
		}
		fresh = append(fresh, item)
	}
	for _, item := range fresh {
		if err := ctl.vacant(item.FileName); err != nil {
			return 0, 0, err
		}
	}
	for i, item := range fresh {
		if err := ctl.save(item.FileName, item.StorageJSON); err != nil {
			return i, len(records) - len(fresh), err
		}
	}
	return len(fresh), len(records) - len(fresh), nil
}

var multiplierRE = regexp.MustCompile(`[0-9]+(?:\.[0-9]+)?\s*[xX×倍]`)

func accountView(a localAccount) map[string]any {
	o := observation(a.c.UID)
	state := o.Status
	if state == "cooldown" && !nowFunc().Before(o.Cooldown) {
		state = ""
	}
	if state == "" {
		state = "ready"
	}
	if a.entry.Unavailable && state == "ready" {
		state = "unavailable"
	}
	if o.Paused {
		state = "quota_exhausted"
	}
	expires := a.c.sessionExpiry()
	if !expires.IsZero() && !nowFunc().Before(expires) {
		state = "reauth_required"
	}
	if a.disabled() {
		state = "disabled"
	}
	modelCacheMu.Lock()
	cached := modelCache[a.c.UID]
	modelCacheMu.Unlock()
	models := []map[string]any{}
	settings := policySnapshot().Settings
	for _, m := range applyModelOrder(cached.models, false) {
		models = append(models, map[string]any{"id": m.ID, "name": m.Name, "key": m.Key, "context": m.Context, "efforts": m.EffortOrder, "default": m.DefaultEffort, "multiplier": multiplierRE.FindString(m.Tag), "vision": m.Vision, "hidden": containsString(settings.Hidden, m.ID), "excluded": len(filterExcludedModels([]doubaoModel{m})) == 0})
	}
	k := a.key()
	return map[string]any{"id": k, "label": "Work · " + strings.ToUpper(k[:6]), "state": state, "disabled": a.disabled(), "expires": expires, "models": models, "source": "brief_list / office", "catalog_at": cached.at, "stale": cached.stale || nowFunc().Sub(cached.at) > modelCacheTTL, "catalog_error": cached.failure, "usage": o, "checkin": policySnapshot().Checkins[k]}
}
func adminJSON(status int, data any) pluginapi.ManagementResponse {
	b, _ := json.Marshal(data)
	return pluginapi.ManagementResponse{StatusCode: status, Headers: http.Header{"Content-Type": {"application/json; charset=utf-8"}, "Cache-Control": {"no-store"}, "X-Content-Type-Options": {"nosniff"}}, Body: b}
}
func adminFailure(status int, code string) pluginapi.ManagementResponse {
	return adminJSON(status, map[string]string{"error": code})
}
func (ctl control) manage(r pluginapi.ManagementRequest) pluginapi.ManagementResponse {
	action := strings.TrimPrefix(r.Path, managementRoot)
	if action == r.Path || managementMethods[action] == "" {
		return passiveNotFound()
	}
	if managementMethods[action] != r.Method {
		return methodNotAllowed()
	}
	var cmd struct {
		IDs      []string          `json:"ids"`
		Disabled *bool             `json:"disabled"`
		Settings *preferences      `json:"settings"`
		Records  []json.RawMessage `json:"records"`
		Confirm  bool              `json:"confirm"`
	}
	if r.Method == "POST" {
		if len(r.Body) > 2<<20 || !json.Valid(r.Body) {
			return adminFailure(400, "invalid_body")
		}
		d := json.NewDecoder(bytes.NewReader(r.Body))
		d.DisallowUnknownFields()
		if d.Decode(&cmd) != nil {
			return adminFailure(400, "invalid_body")
		}
		if getConfig().ReadOnly && action != "catalog" && action != "usage" {
			return adminFailure(403, "read_only")
		}
	}
	if action == "settings" {
		if cmd.Settings == nil || !validSettings(*cmd.Settings) {
			return adminFailure(400, "invalid_settings")
		}
		if updatePolicy(func(j *journal) bool { j.Settings = *cmd.Settings; return true }) != nil {
			return adminFailure(503, "state_unavailable")
		}
		return adminJSON(200, cmd.Settings)
	}
	if action == "import" {
		added, skipped, err := ctl.importNew(cmd.Records)
		status := 200
		if err != nil {
			status = 422
		}
		return adminJSON(status, map[string]any{"added": added, "skipped": skipped, "failed": err != nil})
	}
	if action == "status" {
		writes.Lock()
		defer writes.Unlock()
	}
	list, err := ctl.accounts()
	if err != nil {
		return adminFailure(503, "account_read_failed")
	}
	if action == "snapshot" {
		views := make([]map[string]any, 0, len(list))
		for _, a := range list {
			views = append(views, accountView(a))
		}
		return adminJSON(200, map[string]any{"accounts": views, "version": pluginVersion, "settings": policySnapshot().Settings, "concurrency": getConfig().MaxConcurrency, "read_only": getConfig().ReadOnly, "today": workDate(nowFunc())})
	}
	if len(cmd.IDs) == 0 || len(cmd.IDs) > 40 || action == "status" && (len(cmd.IDs) != 1 || cmd.Disabled == nil) || action == "checkin" && !cmd.Confirm {
		return adminFailure(400, "invalid_selection")
	}
	selected := []localAccount{}
	for _, a := range list {
		if containsString(cmd.IDs, a.key()) {
			selected = append(selected, a)
		}
	}
	if len(selected) != len(cmd.IDs) {
		return adminFailure(404, "unknown_account")
	}
	results := map[string]string{}
	for _, a := range selected {
		k := a.key()
		if a.disabled() && action != "status" {
			results[k] = "disabled"
			continue
		}
		results[k] = "ok"
		switch action {
		case "status":
			var raw map[string]json.RawMessage
			if json.Unmarshal(a.raw, &raw) != nil {
				return adminFailure(422, "invalid_auth")
			}
			raw["disabled"], _ = json.Marshal(*cmd.Disabled)
			merged, _ := json.Marshal(raw)
			if ctl.save(a.entry.Name, merged) != nil {
				return adminFailure(503, "save_failed")
			}
		case "catalog":
			if _, err := reloadModels(ctl.sender, a.c); err != nil {
				results[k] = "catalog_unavailable"
			}
		case "usage":
			if _, err := quotaFetch(pluginapi.QuotaFetchRequest{StorageJSON: a.raw}, ctl.sender); err != nil {
				results[k] = "quota_unavailable"
			}
		case "checkin":
			results[k] = claim(a, ctl.sender, nowFunc())
		}
	}
	return adminJSON(200, results)
}
