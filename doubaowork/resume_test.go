package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func resumeFixture(t *testing.T) (pluginapi.ExecutorRequest, []byte) {
	t.Helper()
	r := chatFixture(t)
	dir := getConfig().StateDir
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	cfg := []byte("state_dir: " + dir + "\npersist_conversations: true\n")
	if err := configure(cfg); err != nil {
		t.Fatal(err)
	}
	return r, cfg
}

func restartChat(t *testing.T, cfg []byte) {
	t.Helper()
	forgetConversations("")
	if err := configure(cfg); err != nil {
		t.Fatal(err)
	}
	storeList(testCredential().UID, fallbackModels())
}

func rejectChat(t *testing.T, r pluginapi.ExecutorRequest, status int) {
	t.Helper()
	_, err := execute(r, fakeSender(func(pluginapi.HTTPRequest) (pluginapi.HTTPResponse, error) {
		t.Fatal("rejected turn reached transport")
		return pluginapi.HTTPResponse{}, nil
	}))
	if statusOf(err) != status {
		t.Fatalf("want %d, got %v", status, err)
	}
}

func TestResumeSevenDays(t *testing.T) {
	now := time.Now()
	nowFunc = func() time.Time { return now }
	t.Cleanup(func() { nowFunc = time.Now })
	r, cfg := resumeFixture(t)
	calls := 0
	sender := fakeSender(func(req pluginapi.HTTPRequest) (pluginapi.HTTPResponse, error) {
		b := inspectWire(t, req)
		calls++
		if len(b.Messages) != 1 || b.Option["need_create_conversation"] != (calls == 1) {
			t.Fatal("branch or replay")
		}
		if calls == 2 && (b.Meta.Index != 9007199254740993 || b.Meta.Section != "77" || b.Meta.ID != "38000000000000001" || b.Messages[0].Blocks[0].Content.Text.Value != "next") {
			t.Fatal("lost cursor or wrong increment")
		}
		i := uint64(9007199254740990 + 2*calls)
		return pluginapi.HTTPResponse{StatusCode: 200, Body: []byte(nativeReply(b.Meta.Local, b.Messages[0].Local, i, i+1))}, nil
	})
	if _, err := execute(r, sender); err != nil {
		t.Fatal(err)
	}
	now = now.Add(7*24*time.Hour - time.Second)
	restartChat(t, cfg)
	r.Payload = []byte(secondTurn)
	if _, err := execute(r, sender); err != nil {
		t.Fatal(err)
	}
	now = now.Add(6 * 24 * time.Hour)
	restartChat(t, cfg)
	r.Payload = []byte(strings.Replace(secondTurn, `]}`, `,{"role":"assistant","content":"answer"},{"role":"user","content":"last"}]}`, 1))
	if _, err := execute(r, sender); err != nil {
		t.Fatal("expiry was not renewed", err)
	}
	now = now.Add(7 * 24 * time.Hour)
	restartChat(t, cfg)
	r.Payload = []byte(strings.Replace(string(r.Payload), `]}`, `,{"role":"assistant","content":"answer"},{"role":"user","content":"again"}]}`, 1))
	rejectChat(t, r, 409)
	r.Payload = []byte(firstTurn)
	restartChat(t, cfg)
	if len(conversations.slots) != 0 || len(conversations.vault.retired) != 1 {
		t.Fatal("expiry retained more than the spent identifier")
	}
	rejectChat(t, r, 409)
	if calls != 3 {
		t.Fatal("unexpected writes")
	}
}

func TestResumeUnconfirmed(t *testing.T) {
	r, cfg := resumeFixture(t)
	_, release, err := beginRequest(r, nil)
	if err != nil {
		t.Fatal(err)
	}
	restartChat(t, cfg) // No reply, release, or graceful commit before the restart.
	release()
	rejectChat(t, r, 409)
	r.Payload = []byte(secondTurn)
	rejectChat(t, r, 409)
}

func TestResumeRefusesLossyTranslation(t *testing.T) {
	r, _ := resumeFixture(t)
	for _, original := range []string{
		`{"store":true,"messages":[{"role":"developer","content":"instructions"},{"role":"user","content":"start"}]}`,
		`{"store":true,"input":[{"role":"system","content":"instructions"},{"role":"user","content":"start"}]}`,
		`{"store":true,"input":[{"type":"function_call_output","output":"drop"},{"role":"user","content":"start"}]}`,
		`{"store":true,"input":"different"}`,
	} {
		r.OriginalRequest = []byte(original)
		rejectChat(t, r, 400)
	}
	r.OriginalRequest = []byte(firstTurn)
	r.Payload = []byte(`{"store":false,` + firstTurn[1:])
	rejectChat(t, r, 400)
	if len(conversations.slots) != 0 {
		t.Fatal("reserved a disallowed request")
	}
}

func TestResumeOptInOnly(t *testing.T) {
	r := chatFixture(t)
	dir := getConfig().StateDir
	savedTurn(t, r, "12")
	if _, err := os.Stat(filepath.Join(dir, vaultName)); !os.IsNotExist(err) {
		t.Fatal("unexpected disk storage")
	}
	restartChat(t, []byte("state_dir: "+dir))
	r.Payload = []byte(secondTurn)
	rejectChat(t, r, 409)
	if configure([]byte("persist_conversations: true")) == nil {
		t.Fatal("implicit storage directory")
	}
	if err := configure([]byte("state_dir: " + dir + "\npersist_conversations: true\nread_only: true")); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatal("read-only created state")
	}
}

func savedTurn(t *testing.T, r pluginapi.ExecutorRequest, id string) {
	t.Helper()
	p, done, err := beginRequest(r, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer done()
	if err := p.commit(&doubaoEvents{cursor: workCursor{id, "77", 42}}, "answer"); err != nil {
		t.Fatal(err)
	}
}

func TestResumeScopedBindings(t *testing.T) {
	r, cfg := resumeFixture(t)
	other := r
	other.Metadata = map[string]any{pluginapi.CallerScopeMetadataKey: "caller-B"}
	second := r
	second.Headers = r.Headers.Clone()
	second.Headers.Set("X-Session-Id", "session-B")
	savedTurn(t, r, "11")
	savedTurn(t, other, "22")
	savedTurn(t, second, "33")
	restartChat(t, cfg)
	for _, name := range []string{"credential", "login", "account", "bot", "model", "mode", "model-key", "edit", "caller", "session"} {
		t.Run(name, func(t *testing.T) {
			q := r
			q.Headers = r.Headers.Clone()
			q.Payload = []byte(secondTurn)
			p, err := prepareRequest(q, nil)
			if err != nil {
				t.Fatal(err)
			}
			switch name {
			case "credential":
				q.AuthID = "new-auth"
			case "login":
				p.Credential.Cookies[0].Value = "changed"
			case "account":
				p.Credential.UID = "new-user"
			case "bot":
				p.Credential.BotID = "new-bot"
			case "model":
				p.ModelName = "new-model"
			case "mode":
				p.Model.ModeID = "new-mode"
			case "model-key":
				p.Model.Key = "new-key"
			case "edit":
				p.Chat.Messages[0].Content = "changed"
			case "caller":
				q.Metadata = map[string]any{pluginapi.CallerScopeMetadataKey: "unknown"}
			case "session":
				q.Headers.Set("X-Session-Id", "unknown")
			}
			if statusOf(p.bind(q)) != 409 || p.Turn.slot != nil {
				t.Fatal("accepted foreign turn")
			}
			if name != "session" && name != "caller" {
				p.Chat, _ = parseChatRequest([]byte(firstTurn))
				if statusOf(p.bind(q)) != 409 {
					t.Fatal("replaced existing conversation")
				}
			}
		})
	}
	for i, q := range []pluginapi.ExecutorRequest{r, other, second} {
		q.Payload = []byte(secondTurn)
		p, done, err := beginRequest(q, nil)
		if err != nil || p.Turn.prior.id != []string{"11", "22", "33"}[i] {
			t.Fatal("caller or session crossed")
		}
		done()
	}
	restartChat(t, cfg)
	r.Payload = []byte(secondTurn)
	rejectChat(t, r, 409) // The prior confirmed cursor must not be restored after an interrupted continuation.
}

func TestResumeRejectsDuplicateUpstream(t *testing.T) {
	r, cfg := resumeFixture(t)
	savedTurn(t, r, "38000000000000001")
	restartChat(t, cfg)
	r.Headers.Set("X-Session-Id", "distinct")
	_, err := execute(r, fakeSender(func(req pluginapi.HTTPRequest) (pluginapi.HTTPResponse, error) {
		b := inspectWire(t, req)
		return pluginapi.HTTPResponse{StatusCode: 200, Body: []byte(nativeReply(b.Meta.Local, b.Messages[0].Local, 1, 2))}, nil
	}))
	if statusOf(err) != 502 {
		t.Fatal("unexpected duplicate upstream binding", err)
	}
	restartChat(t, cfg)
	rejectChat(t, r, 409)
}

func TestResumePrivateStorage(t *testing.T) {
	r, cfg := resumeFixture(t)
	dir := getConfig().StateDir
	path := filepath.Join(dir, vaultName)
	savedTurn(t, r, "38000000000000001")
	if _, err := openVault(dir, make(map[[32]byte]*conversationSlot)); err == nil {
		t.Fatal("second writer admitted")
	}
	if err := configure([]byte("state_dir: " + dir)); err == nil {
		t.Fatal("silent downgrade")
	}
	if !privateDir(path) {
		t.Fatal("vault not private")
	}
	v := conversations.vault
	raw, err := v.read(stateFile, maxVaultBytes)
	if err != nil {
		t.Fatal(err)
	}
	plain, err := v.box.Open(nil, nil, raw, v.aad)
	if err != nil || !bytes.Contains(plain, []byte("38000000000000001")) || bytes.Contains(raw, []byte("38000000000000001")) {
		t.Fatal("cursor not sealed")
	}
	for _, forbidden := range []string{"start", "answer", "session-A", "caller-A", "auth-A", testCredential().UID, "sess-val-1", "doubao-auto"} {
		if bytes.Contains(plain, []byte(forbidden)) {
			t.Fatal("unexpected sensitive field")
		}
	}
	ctl := testControl(t, map[string][]byte{"auth-A.json": r.StorageJSON})
	panel := ctl.manage(pluginapi.ManagementRequest{Method: "GET", Path: managementRoot + "snapshot"})
	if panel.StatusCode != 200 || bytes.Contains(panel.Body, []byte("38000000000000001")) {
		t.Fatal("cursor exposed in snapshot")
	}
	if err := configure(append(cfg, "read_only: true\n"...)); err != nil {
		t.Fatal(err)
	}
	rejectChat(t, r, 403)
	data, err := os.ReadFile(filepath.Join(path, stateFile))
	if err != nil || !bytes.Equal(data, raw) {
		t.Fatal("read-only changed storage")
	}
	restartChat(t, cfg)
	r.Payload = []byte(secondTurn)
	p, done, err := beginRequest(r, nil)
	if err != nil || p.Turn.prior.index != 42 {
		t.Fatal("read-only erased cursor")
	}
	done()
}

func TestResumeRefusesDamagedState(t *testing.T) {
	for _, damage := range []string{"lost-key", "wrong-key", "lost-state", "tamper", "directory", "permissions", "link", "cross-dir", "lost-vault"} {
		t.Run(damage, func(t *testing.T) {
			r, cfg := resumeFixture(t)
			savedTurn(t, r, "900")
			v := conversations.vault
			must := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			switch damage {
			case "lost-key":
				must(v.root.Remove(keyFile))
			case "wrong-key":
				must(v.root.WriteFile(keyFile, make([]byte, 32), 0600))
			case "lost-state":
				must(v.root.Remove(stateFile))
			case "tamper":
				b, err := v.read(stateFile, maxVaultBytes)
				must(err)
				b[len(b)-1] ^= 1
				must(v.root.WriteFile(stateFile, b, 0600))
			case "directory":
				must(v.dir.Chmod(0755))
			case "permissions":
				must(v.root.Chmod(keyFile, 0644))
			case "link":
				must(v.root.Rename(keyFile, "old.key"))
				must(v.root.Symlink("old.key", keyFile))
			case "lost-vault":
				dir := getConfig().StateDir
				if !filepath.IsAbs(dir) || v.root.Name() != filepath.Join(dir, vaultName) {
					t.Fatal("not the test vault")
				}
				must(os.Rename(v.root.Name(), filepath.Join(dir, "lost")))
			case "cross-dir":
				d := t.TempDir()
				must(os.Chmod(d, 0700))
				must(os.WriteFile(filepath.Join(d, vaultMarker), nil, 0600))
				must(os.CopyFS(filepath.Join(d, vaultName), v.root.FS()))
				must(os.Chmod(filepath.Join(d, vaultName), 0700))
				for _, name := range []string{keyFile, stateFile} {
					must(os.Chmod(filepath.Join(d, vaultName, name), 0600))
				}
				if err := configure([]byte("state_dir: " + d + "\npersist_conversations: true")); err == nil {
					t.Fatal("accepted transplanted state")
				}
				return
			}
			r.Payload = []byte(secondTurn)
			rejectChat(t, r, 409)
			forgetConversations("")
			if configure(cfg) == nil {
				t.Fatal("recreated or trusted damaged state")
			}
		})
	}
}

func TestResumeFailedCommit(t *testing.T) {
	r, cfg := resumeFixture(t)
	savedTurn(t, r, "38000000000000001")
	r.Payload = []byte(secondTurn)
	v := conversations.vault
	calls := 0
	_, err := execute(r, fakeSender(func(req pluginapi.HTTPRequest) (pluginapi.HTTPResponse, error) {
		calls++
		wire := inspectWire(t, req)
		if err := v.root.Chmod(stateFile, 0644); err != nil {
			t.Fatal(err)
		}
		return pluginapi.HTTPResponse{StatusCode: 200, Body: []byte(nativeReply("", wire.Messages[0].Local, 43, 44))}, nil
	}))
	if statusOf(err) != 409 || calls != 1 || !v.failed {
		t.Fatal("failed commit reported success", err)
	}
	if err := v.root.Chmod(stateFile, 0600); err != nil {
		t.Fatal(err)
	}
	restartChat(t, cfg)
	rejectChat(t, r, 409)
	r.Payload = []byte(firstTurn)
	rejectChat(t, r, 409)
}

func TestResumeCapacity(t *testing.T) {
	r, cfg := resumeFixture(t)
	savedTurn(t, r, "17")
	for i := 0; i < maxSessionKeys-1; i++ {
		conversations.vault.retired[fingerprint(i)] = true
	}
	if err := persistLocked(); err != nil {
		t.Fatal(err)
	}
	restartChat(t, cfg)
	other := r
	other.Headers = r.Headers.Clone()
	other.Headers.Set("X-Session-Id", "new-session")
	rejectChat(t, other, 429)
	r.Payload = []byte(secondTurn)
	p, release, err := beginRequest(r, nil)
	if err != nil || p.Turn.prior.id != "17" {
		t.Fatal("lost active chat at capacity")
	}
	release()
}

func TestResumeRevocation(t *testing.T) {
	for _, action := range []string{"relogin", "disable", "reimport", "late"} {
		t.Run(action, func(t *testing.T) {
			r, cfg := resumeFixture(t)
			savedTurn(t, r, "101")
			c := testCredential()
			files := map[string][]byte{"auth-A.json": r.StorageJSON}
			ctl := testControl(t, files)
			switch action {
			case "relogin":
				if err := restoredLogin(c.UID); err != nil {
					t.Fatal(err)
				}
			case "disable":
				body, _ := json.Marshal(map[string]any{"ids": []string{accountKey(c.UID)}, "disabled": true})
				resp := ctl.manage(pluginapi.ManagementRequest{Method: "POST", Path: managementRoot + "status", Body: body})
				if resp.StatusCode != 200 || !disabledJSON(files["auth-A.json"]) {
					t.Fatal("disable failed")
				}
			case "reimport":
				delete(files, "auth-A.json")
				if n, _, err := ctl.importNew([]json.RawMessage{r.StorageJSON}); err != nil || n != 1 {
					t.Fatal(err)
				}
			case "late":
				r.Payload = []byte(secondTurn)
				p, done, err := beginRequest(r, nil)
				if err != nil {
					t.Fatal(err)
				}
				if err = restoredLogin(c.UID); err != nil {
					t.Fatal(err)
				}
				if p.commit(&doubaoEvents{cursor: workCursor{"101", "77", 44}}, "answer") == nil {
					t.Fatal("stale writer admitted")
				}
				done()
			}
			restartChat(t, cfg)
			r.Payload = []byte(secondTurn)
			rejectChat(t, r, 409)
			r.Payload = []byte(firstTurn)
			rejectChat(t, r, 409)
		})
	}
}

func TestResumeExclusiveLease(t *testing.T) {
	r, cfg := resumeFixture(t)
	savedTurn(t, r, "101")
	restartChat(t, cfg)
	r.Payload = []byte(secondTurn)
	var wg sync.WaitGroup
	ok := make(chan *workTurn, 16)
	for range 16 {
		wg.Go(func() {
			p, err := prepareRequest(r, nil)
			if err != nil {
				t.Error(err)
				return
			}
			if err = p.bind(r); err == nil {
				ok <- p.Turn
			} else if statusOf(err) != 409 {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if len(ok) != 1 {
		t.Fatal("unexpected leases", len(ok))
	}
	(<-ok).release()
}

func TestResumeStalePlan(t *testing.T) {
	r, _ := resumeFixture(t)
	p, err := prepareRequest(r, nil)
	if err != nil {
		t.Fatal(err)
	}
	q, err := prepareRequest(r, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := p.bind(r); err != nil {
		t.Fatal(err)
	}
	defer p.Turn.release()
	if err := restoredLogin(p.Credential.UID); err != nil {
		t.Fatal(err)
	}
	if _, err := p.httpRequest(); err == nil {
		t.Fatal("invalidated turn reached wire")
	}
	r.Headers.Set("X-Session-Id", "queued")
	if err := q.bind(r); statusOf(err) != 409 {
		t.Fatal("queued turn bound after account change")
	}
}

func TestResumeDisableWithFailedVault(t *testing.T) {
	r, _ := resumeFixture(t)
	savedTurn(t, r, "812")
	files := map[string][]byte{"auth-A.json": r.StorageJSON}
	ctl := testControl(t, files)
	if err := conversations.vault.root.Chmod(stateFile, 0644); err != nil {
		t.Fatal(err)
	}
	for _, disabled := range []bool{true, false} {
		body, _ := json.Marshal(map[string]any{"ids": []string{accountKey(testCredential().UID)}, "disabled": disabled})
		resp := ctl.manage(pluginapi.ManagementRequest{Method: "POST", Path: managementRoot + "status", Body: body})
		if resp.StatusCode != 503 || !disabledJSON(files["auth-A.json"]) {
			t.Fatal("account usable after failed revocation")
		}
	}
}
