package main

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

const (
	resumeTTL        = 7 * 24 * time.Hour
	maxConversations = 2048
	maxSessionKeys   = 65536
	maxVaultBytes    = 6 << 20
	vaultName        = "work-sessions"
	vaultMarker      = vaultName + ".initialized"
	keyFile          = "vault.key"
	stateFile        = "sessions.enc"
)

var errVault = errors.New("Work conversation storage unavailable; check the private directory, lock, key and encrypted state")

// This is the only serialization of an upstream cursor. No messages, credentials,
// raw caller IDs or busy flags. A missing cursor means delivery was uncertain.
type savedConversation struct {
	Key, Binding, History [32]byte
	Account, ID, Section  string
	Index                 uint64
	Expires               time.Time
}

type savedConversations struct {
	Active  []savedConversation
	Retired []byte // Only the hashes of spent caller/session pairs, never their bindings.
}

type conversationVault struct {
	root               *os.Root
	dir                *os.File // Single writer, including across overlapping CPA processes.
	box                cipher.AEAD
	aad                []byte
	keyHash, stateHash [32]byte
	retired            map[[32]byte]bool
	failed             bool
}

func (v *conversationVault) close() {
	if v != nil {
		v.dir.Close()
		v.root.Close()
	}
}

func privateDir(name string) bool {
	s, err := os.Lstat(name)
	return err == nil && s.IsDir() && s.Mode().Perm() == 0700 && s.Sys().(*syscall.Stat_t).Uid == uint32(os.Geteuid())
}

func hasVaultMarker(parent string) bool {
	s, err := os.Lstat(filepath.Join(parent, vaultMarker))
	return err == nil && s.Mode().IsRegular() && s.Mode().Perm() == 0600 && s.Size() == 0 && s.Sys().(*syscall.Stat_t).Uid == uint32(os.Geteuid())
}

func (v *conversationVault) read(name string, limit int64) ([]byte, error) {
	s, err := v.root.Lstat(name)
	if err != nil || !s.Mode().IsRegular() || s.Mode().Perm() != 0600 || s.Size() > limit {
		return nil, errVault
	}
	stat := s.Sys().(*syscall.Stat_t)
	if stat.Uid != uint32(os.Geteuid()) || stat.Nlink != 1 {
		return nil, errVault
	}
	f, err := v.root.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, errVault
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil || !os.SameFile(opened, s) {
		return nil, errVault
	}
	b, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil || int64(len(b)) != s.Size() {
		return nil, errVault
	}
	return b, nil
}

// Replace only after fsync. A torn initial setup is not a new installation.
func (v *conversationVault) write(name string, b []byte) error {
	tmp := ".pending-" + randomHex(16)
	f, err := v.root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return errVault
	}
	defer v.root.Remove(tmp)
	if _, err = f.Write(b); err == nil {
		err = f.Sync()
	}
	if f.Close() != nil || err != nil || v.root.Rename(tmp, name) != nil || v.dir.Sync() != nil {
		return errVault
	}
	return nil
}

func openVault(parent string, slots map[[32]byte]*conversationSlot) (*conversationVault, error) {
	if !filepath.IsAbs(parent) || filepath.Clean(parent) != parent || filepath.Dir(parent) == parent || !privateDir(parent) {
		return nil, errVault
	}
	path := filepath.Join(parent, vaultName)
	_, err := os.Lstat(path)
	fresh := os.IsNotExist(err)
	if fresh {
		// Detect loss of the whole vault subdirectory, not just a single file.
		f, e := os.OpenFile(filepath.Join(parent, vaultMarker), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if e != nil {
			return nil, errVault
		}
		if f.Close() != nil || os.Mkdir(path, 0700) != nil {
			return nil, errVault
		}
		p, e := os.Open(parent)
		if e != nil {
			return nil, errVault
		}
		defer p.Close()
		if p.Sync() != nil {
			return nil, errVault
		}
	}
	if !privateDir(path) || !hasVaultMarker(parent) {
		return nil, errVault
	}
	root, err := os.OpenRoot(path)
	if err != nil {
		return nil, errVault
	}
	dir, err := root.Open(".")
	if err != nil {
		root.Close()
		return nil, errVault
	}
	v := &conversationVault{root: root, dir: dir, aad: []byte("doubaowork-sessions-v1\x00" + path), retired: make(map[[32]byte]bool)}
	if syscall.Flock(int(dir.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) != nil || v.load(fresh, slots) != nil {
		v.close()
		return nil, errVault
	}
	return v, nil
}

func (v *conversationVault) load(fresh bool, slots map[[32]byte]*conversationSlot) error {
	var key []byte
	var err error
	if fresh {
		key = make([]byte, 32)
		if _, err = rand.Read(key); err != nil || v.write(keyFile, key) != nil {
			return errVault
		}
	} else {
		key, err = v.read(keyFile, 32)
		if err != nil || len(key) != 32 {
			return errVault
		}
	}
	v.keyHash = sha256.Sum256(key)
	block, err := aes.NewCipher(key)
	if err != nil {
		return errVault
	}
	v.box, err = cipher.NewGCMWithRandomNonce(block)
	if err != nil {
		return errVault
	}
	if fresh {
		return v.save(slots)
	}
	b, err := v.read(stateFile, maxVaultBytes)
	if err != nil {
		return errVault
	}
	v.stateHash = sha256.Sum256(b)
	plain, err := v.box.Open(nil, nil, b, v.aad)
	var db savedConversations
	if err != nil || json.Unmarshal(plain, &db) != nil || len(db.Active) > maxConversations || len(db.Retired)%32 != 0 || len(db.Retired)/32+len(db.Active) > maxSessionKeys {
		return errVault
	}
	for len(db.Retired) != 0 {
		v.retired[[32]byte(db.Retired)] = true
		db.Retired = db.Retired[32:]
	}
	for _, row := range db.Active {
		c := workCursor{row.ID, row.Section, row.Index}
		if slots[row.Key] != nil || v.retired[row.Key] || row.Account == "" || row.Expires.IsZero() ||
			(c != (workCursor{}) && (positiveID(c.id) == 0 || positiveID(c.section) == 0 || c.index == 0)) {
			return errVault
		}
		slots[row.Key] = &conversationSlot{account: row.Account, binding: row.Binding, previous: c, transcript: row.History, expires: row.Expires}
	}
	return nil
}

// Never overwrite a lost, replaced or externally modified file from memory.
func (v *conversationVault) intact() bool {
	path := v.root.Name()
	if v.failed || !privateDir(filepath.Dir(path)) || !privateDir(path) || !hasVaultMarker(filepath.Dir(path)) {
		return false
	}
	s, err := os.Lstat(path)
	opened, e := v.dir.Stat()
	if err != nil || e != nil || !os.SameFile(s, opened) {
		return false
	}
	key, err := v.read(keyFile, 32)
	if err != nil || sha256.Sum256(key) != v.keyHash {
		return false
	}
	b, err := v.read(stateFile, maxVaultBytes)
	return err == nil && sha256.Sum256(b) == v.stateHash
}

func (v *conversationVault) save(slots map[[32]byte]*conversationSlot) error {
	var db savedConversations
	for k, s := range slots {
		c := s.previous
		db.Active = append(db.Active, savedConversation{k, s.binding, s.transcript, s.account, c.id, c.section, c.index, s.expires})
	}
	for k := range v.retired {
		db.Retired = append(db.Retired, k[:]...)
	}
	plain, err := json.Marshal(db)
	if err != nil {
		return errVault
	}
	b := v.box.Seal(nil, nil, plain, v.aad)
	if len(b) > maxVaultBytes || v.write(stateFile, b) != nil {
		return errVault
	}
	v.stateHash = sha256.Sum256(b)
	return nil
}

// All state transitions, including invalidation, run under conversations.Mutex.
func persistLocked() error {
	v := conversations.vault
	if v != nil && (!v.intact() || v.save(conversations.slots) != nil) {
		v.failed = true
		return storageFailure()
	}
	return nil
}

func storageFailure() error {
	return pluginabiError("work_storage_unavailable", "Work conversation state unavailable; do not replay this turn", 409)
}
