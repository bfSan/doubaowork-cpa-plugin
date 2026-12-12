package main

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
)

// maxStateLength is the host's OAuth state limit. The sealed blob fits well
// inside it because the active QR flow lives in memory and is keyed by Flow.
const maxStateLength = 128

// loginState is the compact flow context CPA's opaque state carries between
// auth.login.start and auth.login.poll.
type loginState struct {
	Expires int64
	Flow    []byte
}

var stateKeyMu sync.Mutex

func loadStateKey(authDir string) ([]byte, error) {
	if authDir == "" {
		return nil, errors.New("CPA auth directory unavailable")
	}
	stateKeyMu.Lock()
	defer stateKeyMu.Unlock()
	if err := os.MkdirAll(authDir, 0700); err != nil {
		return nil, errors.New("cannot create auth directory")
	}
	path := filepath.Join(authDir, ".doubaowork-oauth-state.key")
	key, err := os.ReadFile(path)
	if err == nil {
		if len(key) != 32 {
			return nil, errors.New("invalid state encryption key")
		}
		return key, nil
	}
	if !os.IsNotExist(err) {
		return nil, errors.New("cannot read state encryption key")
	}
	key = make([]byte, 32)
	if _, err = io.ReadFull(rand.Reader, key); err != nil {
		return nil, errors.New("cannot create state encryption key")
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if os.IsExist(err) {
		key, err = os.ReadFile(path)
		if err != nil || len(key) != 32 {
			return nil, errors.New("cannot read state encryption key")
		}
		return key, nil
	}
	if err != nil {
		return nil, errors.New("cannot persist state encryption key")
	}
	_, err = f.Write(key)
	if err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil || closeErr != nil {
		_ = os.Remove(path)
		return nil, errors.New("cannot persist state encryption key")
	}
	return key, nil
}

func newNonce() ([]byte, error) {
	b := make([]byte, 16)
	_, err := io.ReadFull(rand.Reader, b)
	return b, err
}

func randomHex(n int) string {
	b := make([]byte, n)
	if _, err := io.ReadFull(rand.Reader, b); err != nil {
		return ""
	}
	return hex.EncodeToString(b)
}

// newUUID returns a version-4 dashed UUID string.
func newUUID() string {
	b, err := newNonce()
	if err != nil {
		return "00000000-0000-4000-8000-000000000000"
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

func sealState(key []byte, s loginState) (string, error) {
	if len(s.Flow) != 16 || s.Expires <= 0 {
		return "", errors.New("unsupported login flow state")
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	nonce := make([]byte, 12)
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return "", errors.New("cannot generate login state")
	}
	plain := make([]byte, 24)
	binary.BigEndian.PutUint64(plain[0:8], uint64(s.Expires))
	copy(plain[8:24], s.Flow)
	sealed := append(nonce, gcm.Seal(nil, nonce, plain, []byte("doubaowork-login-v1"))...)
	encoded := base64.RawURLEncoding.EncodeToString(sealed)
	if len(encoded) > maxStateLength {
		return "", errors.New("login state exceeds the CPA state length limit")
	}
	return encoded, nil
}

func openState(key []byte, encoded string) (loginState, error) {
	var s loginState
	if len(encoded) > maxStateLength {
		return s, errors.New("invalid login state")
	}
	raw, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil || len(raw) != 52 {
		return s, errors.New("invalid login state")
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return s, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return s, err
	}
	plain, err := gcm.Open(nil, raw[:12], raw[12:], []byte("doubaowork-login-v1"))
	if err != nil || len(plain) != 24 {
		return s, errors.New("invalid login state")
	}
	expires := int64(binary.BigEndian.Uint64(plain[0:8]))
	if expires <= 0 {
		return s, errors.New("invalid login state")
	}
	return loginState{
		Expires: expires,
		Flow:    append([]byte(nil), plain[8:24]...),
	}, nil
}
