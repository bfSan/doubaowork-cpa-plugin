package main

import (
	"crypto/sha256"
	"encoding/json"
	"strings"
	"sync"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

// Conversation IDs are upstream capabilities. Never take one from a client,
// share on a prompt prefix, put it in a snapshot or persist it in the journal.
type workCursor struct {
	id, section string
	index       uint64
}

type conversationSlot struct {
	account    string
	binding    [32]byte
	previous   workCursor
	transcript [32]byte
	owner      *workTurn
	expires    time.Time
}

var conversations = struct {
	sync.Mutex
	slots map[[32]byte]*conversationSlot
	vault *conversationVault
	epoch uint64 // Reject plans queued before reconfiguration or credential revocation.
}{slots: make(map[[32]byte]*conversationSlot)}

func forgetConversations(account string) error {
	conversations.Lock()
	defer conversations.Unlock()
	conversations.epoch++
	if account == "" { // Shutdown drops only process-local state.
		conversations.vault.close()
		conversations.vault = nil
		clear(conversations.slots)
		return nil
	}
	cfg := getConfig()
	if cfg.ReadOnly || (cfg.PersistConversations && (conversations.vault == nil || conversations.vault.failed)) {
		return storageFailure()
	}
	return retireLocked(account, time.Time{})
}

func retireLocked(account string, now time.Time) error {
	changed := false
	for key, slot := range conversations.slots {
		if (account != "" && slot.account == account) || (account == "" && slot.owner == nil && !now.Before(slot.expires)) {
			if v := conversations.vault; v != nil {
				v.retired[key] = true
			}
			delete(conversations.slots, key)
			changed = true
		}
	}
	if changed {
		return persistLocked()
	}
	return nil
}

func expireConversations(now time.Time) {
	conversations.Lock()
	defer conversations.Unlock()
	if conversations.vault != nil {
		_ = retireLocked("", now)
	}
}

// An unbound turn cannot be sent. Never use TOOL_MESSAGE as a no-store mode.
type workTurn struct {
	queries []string
	key     [32]byte
	local   string
	prior   workCursor
	claimed string
	slot    *conversationSlot
}

func newWorkTurn(chat parsedChatRequest) *workTurn {
	t := &workTurn{queries: make([]string, len(chat.Messages)-chat.Current)}
	for i := range t.queries {
		t.queries[i] = newUUID()
	}
	return t
}

func fingerprint(value any) [32]byte {
	data, _ := json.Marshal(value)
	return sha256.Sum256(data)
}

// Only a client-supplied conversation signal is stable enough. In particular
// the host's canonical_session_id can be derived from identical first prompts.
func sessionSignal(req pluginapi.ExecutorRequest, bodyID string) (string, error) {
	for header, values := range req.Headers {
		switch strings.ToLower(header) {
		case "x-claude-code-session-id", "session-id", "session_id", "x-session-id":
		default:
			continue
		}
		for _, v := range values {
			if v == "" || (bodyID != "" && bodyID != v) {
				return "", pluginabiError("invalid_request", "ambiguous session identifier", 400)
			}
			bodyID = v
		}
	}
	if len(bodyID) > 256 || strings.TrimSpace(bodyID) != bodyID || strings.ContainsAny(bodyID, "\x00\r\n\t,") {
		return "", pluginabiError("invalid_request", "invalid session identifier", 400)
	}
	return bodyID, nil
}

// Do not let a duplicate field override an explicit refusal to store a turn.
type storageConsent string

func (s *storageConsent) UnmarshalJSON(raw []byte) error {
	if getConfig().NativeTools && string(raw) == "null" {
		return nil
	}
	if *s != "" || (string(raw) != "true" && string(raw) != "false") {
		return pluginabiError("invalid_request", "expected a single boolean store value", 400)
	}
	*s = storageConsent(raw)
	return nil
}

// Check the original client envelope as well as CPA's translated Chat payload.
// A generated session header or a host default is not consent to create a chat.
func validateWorkContext(req pluginapi.ExecutorRequest, c parsedChatRequest) error {
	if getConfig().ReadOnly {
		return pluginabiError("read_only", "Work inference writes a conversation and is disabled in read-only mode", 403)
	}
	unsupported := pluginabiError("unsupported_work_context", "Work accepts alternating user/assistant text only; use a model API for instructions, tools, images or structured output", 400)
	if c.HasImageInput || c.Structured || len(c.Tools) != 0 {
		return unsupported
	}
	for i, m := range c.Messages {
		if len(m.ToolCalls) != 0 || (i%2 == 0 && m.Role != "user") || (i%2 == 1 && m.Role != "assistant") {
			return unsupported
		}
	}
	var original struct {
		Store         storageConsent    `json:"store"`
		Messages      []json.RawMessage `json:"messages"`
		Input         json.RawMessage   `json:"input"`
		N             *int              `json:"n"`
		Stop          json.RawMessage   `json:"stop"`
		StopSequences json.RawMessage   `json:"stop_sequences"`
		Temperature   *float64          `json:"temperature"`
		TopP          *float64          `json:"top_p"`
		Seed          *int64            `json:"seed"`
		System        json.RawMessage   `json:"system"`
		Instructions  json.RawMessage   `json:"instructions"`
		Previous      json.RawMessage   `json:"previous_response_id"`
		Conversation  json.RawMessage   `json:"conversation"`
		Functions     json.RawMessage   `json:"functions"`
		FunctionCall  json.RawMessage   `json:"function_call"`
		Tools         []json.RawMessage `json:"tools"`
		Choice        json.RawMessage   `json:"tool_choice"`
	}
	source := req.OriginalRequest
	if len(source) == 0 {
		source = req.Payload
	}
	if json.Unmarshal(source, &original) != nil {
		return pluginabiError("invalid_request", "invalid original Work request; store must be one boolean", 400)
	}
	if original.System != nil || original.Instructions != nil ||
		original.Previous != nil || original.Conversation != nil || original.Functions != nil ||
		original.FunctionCall != nil || len(original.Tools) > 0 && string(original.Choice) != `"none"` {
		return unsupported
	}
	if original.N != nil && *original.N != 1 || original.Stop != nil || original.StopSequences != nil ||
		original.Temperature != nil || original.TopP != nil || original.Seed != nil {
		return pluginabiError("unsupported_work_sampling", "Work cannot honor sampling, multiple completions or custom stop sequences", 400)
	}
	if c.NoStore || original.Store == "false" || (c.Current == 0 && original.Store != "true") {
		return pluginabiError("work_requires_storage", "Work creates a potentially visible conversation. Only start with store:true and a unique X-Session-Id if this is intended", 400)
	}
	// A translator may remove a developer message or tool item before Chat parsing.
	if original.Input != nil {
		if original.Messages != nil {
			return unsupported
		}
		if original.Input[0] == '"' {
			var text string
			if json.Unmarshal(original.Input, &text) != nil || len(c.Messages) != 1 || text != c.Messages[0].Content {
				return unsupported
			}
			return nil
		}
		if json.Unmarshal(original.Input, &original.Messages) != nil {
			return unsupported
		}
	}
	if len(original.Messages) != len(c.Messages) {
		return unsupported
	}
	if len(req.OriginalRequest) != 0 {
		for i, raw := range original.Messages {
			m, img, err := normalizeChatMessage(raw)
			if err != nil || img || len(m.ToolCalls) != 0 || m.Role != c.Messages[i].Role || m.Content != c.Messages[i].Content {
				return unsupported
			}
		}
	}
	return nil
}

func (p requestPlan) bind(req pluginapi.ExecutorRequest) error {
	c := p.Chat
	scope, _ := req.Metadata[pluginapi.CallerScopeMetadataKey].(string)
	if strings.TrimSpace(scope) == "" || strings.TrimSpace(req.AuthID) == "" {
		return pluginabiError("work_scope_required", "Work requires CPA caller and credential identity", 400)
	}
	id, err := sessionSignal(req, c.SessionID)
	if err != nil {
		return err
	}
	if id == "" {
		return pluginabiError("work_session_required", "Send a unique X-Session-Id for this conversation", 400)
	}
	account := accountKey(p.Credential.UID)
	key := fingerprint([]string{scope, id})
	binding := fingerprint([]string{account, req.AuthID, p.Credential.effectiveBotID(), p.ModelName, p.Model.Key, p.Model.ModeID,
		findCookie(p.Credential.Cookies, "sessionid"), findCookie(p.Credential.Cookies, "sessionid_ss"), findCookie(p.Credential.Cookies, "sid_tt")})
	previous := fingerprint(c.Messages[:c.Current])
	conversations.Lock()
	defer conversations.Unlock()
	cfg := getConfig()
	if cfg.ReadOnly {
		return pluginabiError("read_only", "Work inference disabled while waiting for the account", 403)
	}
	v := conversations.vault
	if p.epoch != conversations.epoch || cfg.PersistConversations && (v == nil || v.failed) {
		return storageFailure()
	}
	now := nowFunc()
	if err := retireLocked("", now); err != nil {
		return err
	}
	slot := conversations.slots[key]
	if slot == nil {
		if c.Current != 0 || (v != nil && v.retired[key]) {
			return pluginabiError("work_history_unavailable", "Work cannot import history; this caller, credential, model and session must match the preceding turn", 409)
		}
		if len(conversations.slots) >= maxConversations || (v != nil && len(v.retired)+len(conversations.slots) >= maxSessionKeys) {
			return pluginabiError("work_session_capacity", "Work conversation capacity reached", 429)
		}
		slot = &conversationSlot{account: account, binding: binding, expires: now.Add(resumeTTL)}
		conversations.slots[key] = slot
	} else {
		if slot.owner != nil || slot.previous.id == "" {
			return pluginabiError("session_conflict", "conversation in progress or previous delivery uncertain; use a new session", 409)
		}
		if c.Current == 0 || previous != slot.transcript || slot.binding != binding {
			return pluginabiError("work_history_mismatch", "Send the exact previous transcript followed by one new user message; no branch was created", 409)
		}
	}
	prior := slot.previous
	slot.previous = workCursor{} // uncertain until the final event has been delivered
	if v != nil {
		slot.transcript = [32]byte{}
	}
	if err := persistLocked(); err != nil {
		return err
	}
	slot.owner = p.Turn
	p.Turn.slot, p.Turn.key, p.Turn.prior = slot, key, prior
	p.Turn.claimed = prior.id
	if c.Current == 0 {
		p.Turn.local = "local_" + strings.ReplaceAll(newUUID(), "-", "")
	}
	return nil
}

func (t *workTurn) active() bool {
	conversations.Lock()
	defer conversations.Unlock()
	return t != nil && t.slot != nil && conversations.slots[t.key] == t.slot && t.slot.owner == t &&
		(conversations.vault == nil || !conversations.vault.failed)
}

// Reject an upstream ACK which would link two live chats on the same account.
func (t *workTurn) claim(id string) bool {
	conversations.Lock()
	defer conversations.Unlock()
	if conversations.slots[t.key] != t.slot || t.slot.owner != t {
		return false
	}
	for _, s := range conversations.slots {
		if s != t.slot && s.account == t.slot.account && (s.previous.id == id || s.owner != nil && s.owner.claimed == id) {
			return false
		}
	}
	t.claimed = id
	return true
}

func (t *workTurn) release() {
	if t == nil || t.slot == nil {
		return
	}
	conversations.Lock()
	defer conversations.Unlock()
	if t.slot.owner != t {
		return
	}
	t.slot.owner = nil
	if conversations.vault == nil {
		t.slot.expires = nowFunc().Add(30 * time.Minute)
	}
}

func (p requestPlan) commit(parser *doubaoEvents, answer string) error {
	if p.Turn == nil || p.Turn.slot == nil {
		return storageFailure()
	}
	digest := fingerprint(append(p.Chat.Messages, normalizedMessage{Role: "assistant", Content: answer}))
	conversations.Lock()
	defer conversations.Unlock()
	slot := p.Turn.slot
	if conversations.slots[p.Turn.key] != slot || slot.owner != p.Turn || slot.previous.id != "" {
		return storageFailure()
	}
	slot.previous, slot.transcript = parser.cursor, digest
	slot.expires = nowFunc().Add(resumeTTL)
	if err := persistLocked(); err != nil {
		slot.previous, slot.transcript = workCursor{}, [32]byte{}
		return err
	}
	return nil
}
