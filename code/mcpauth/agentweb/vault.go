package agentweb

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/json/v2"
	"errors"
	"fmt"
	"sync"
	"time"
)

// A Token is a user's credential at a provider: what the agent's tools
// send, what renews it, and when the first runs out by the service's
// own clock.
type Token struct {
	Access  string    `json:"access"`
	Refresh string    `json:"refresh"`
	Expiry  time.Time `json:"expiry"`
}

// ErrNotConnected means the user hasn't connected an account at the
// provider, or the connection was lost and must be made again.
var ErrNotConnected = errors.New("not connected")

// tag::vault[]

// A Vault keeps users' credentials for the providers they connected,
// encrypted with AES-256-GCM. Each row is sealed with its user and
// provider as additional data, so a row copied under another user's
// key, by a bug or by someone with write access to the table, fails to
// open instead of handing one user's account to another.
type Vault struct {
	aead cipher.AEAD
	mu   sync.Mutex
	rows map[string][]byte // stands in for a table: row key to nonce and ciphertext
}

// NewVault returns a vault that encrypts with key, 32 bytes. In
// production the key comes from a key management service, never from
// the database that holds the rows.
func NewVault(key []byte) (*Vault, error) {
	block, err := aes.NewCipher(key)
	if err != nil || len(key) != 32 {
		return nil, errors.New("vault: the key must be 32 bytes")
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("vault: %w", err)
	}
	return &Vault{aead: aead, rows: map[string][]byte{}}, nil
}

// Put stores t as user's credential at provider, replacing any before.
func (v *Vault) Put(user, provider string, t Token) error {
	plain, err := json.Marshal(t)
	if err != nil {
		return fmt.Errorf("vault: %w", err)
	}
	nonce := make([]byte, v.aead.NonceSize())
	rand.Read(nonce) // never returns an error
	ad := rowKey(user, provider)
	sealed := v.aead.Seal(nonce, nonce, plain, ad) // <1>
	v.mu.Lock()
	defer v.mu.Unlock()
	v.rows[string(ad)] = sealed
	return nil
}

// Get returns user's credential at provider, or ErrNotConnected.
func (v *Vault) Get(user, provider string) (Token, error) {
	var t Token
	ad := rowKey(user, provider)
	v.mu.Lock()
	sealed, ok := v.rows[string(ad)]
	v.mu.Unlock()
	n := v.aead.NonceSize()
	if !ok || len(sealed) < n {
		return t, ErrNotConnected
	}
	plain, err := v.aead.Open(nil, sealed[:n], sealed[n:], ad) // <2>
	if err != nil {
		return t, fmt.Errorf("vault: %s's credential at %s doesn't open: %w",
			user, provider, err)
	}
	if err := json.Unmarshal(plain, &t); err != nil {
		return t, fmt.Errorf("vault: %w", err)
	}
	return t, nil
}

// end::vault[]

// Delete removes user's credential at provider.
func (v *Vault) Delete(user, provider string) {
	v.mu.Lock()
	defer v.mu.Unlock()
	delete(v.rows, string(rowKey(user, provider)))
}

// rowKey names a row, and is the additional data it is sealed with: a
// JSON array, so no user or provider name can be made to look like
// another pair.
func rowKey(user, provider string) []byte {
	b, _ := json.Marshal([]string{"agentweb vault v1", user, provider})
	return b
}
