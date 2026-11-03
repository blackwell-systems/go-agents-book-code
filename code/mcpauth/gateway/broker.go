package gateway

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	tokenExchange   = "urn:ietf:params:oauth:grant-type:token-exchange"
	accessTokenType = "urn:ietf:params:oauth:token-type:access_token"
)

// tag::broker[]

// A Broker trades the token an agent sent the gateway for one issued
// for the upstream a call goes to, with only the scopes that call
// needs, through OAuth token exchange (RFC 8693). The agent's token
// never leaves the gateway, and no upstream ever sees a token it could
// replay somewhere else. The gateway authenticates to the token
// endpoint as its own confidential client.
type Broker struct {
	TokenURL         string
	ClientID, Secret string
	Client           *http.Client
	Now              func() time.Time

	mu    sync.Mutex
	cache map[string]issued // by exchangeKey
}

type issued struct {
	token   string
	expires time.Time
}

// end::broker[]

// margin is how long before a token's expiry the broker stops using
// it, so a call that starts just before can't arrive just after.
const margin = 10 * time.Second

// tag::exchange[]

// Token returns a token for resource with scopes, for the user and
// agent behind subject, the agent's own token. It reuses one it
// exchanged before until shortly before it expires.
func (b *Broker) Token(ctx context.Context, subject, resource string,
	scopes []string) (string, error) {
	key := exchangeKey(subject, resource, scopes)
	if tok, ok := b.cached(key); ok {
		return tok, nil
	}
	form := url.Values{"grant_type": {tokenExchange},
		"subject_token": {subject}, "subject_token_type": {accessTokenType},
		"requested_token_type": {accessTokenType},
		"resource":             {resource}, "scope": {strings.Join(scopes, " ")}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, b.TokenURL,
		strings.NewReader(form.Encode()))
	if err != nil {
		return "", fmt.Errorf("broker: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.SetBasicAuth(url.QueryEscape(b.ClientID), url.QueryEscape(b.Secret))
	var r struct {
		AccessToken     string `json:"access_token"`
		IssuedTokenType string `json:"issued_token_type"`
		ExpiresIn       int    `json:"expires_in"`
		Error           string `json:"error"`
		Description     string `json:"error_description"`
	}
	status, err := b.post(req, &r)
	switch {
	case err != nil:
		return "", err
	case status != http.StatusOK:
		return "", fmt.Errorf("broker: %s: %s", r.Error, r.Description)
	case r.IssuedTokenType != accessTokenType || r.AccessToken == "":
		return "", fmt.Errorf("broker: got a %q, not an access token",
			r.IssuedTokenType)
	}
	b.store(key, r.AccessToken,
		b.now().Add(time.Duration(r.ExpiresIn)*time.Second-margin))
	return r.AccessToken, nil
}

// end::exchange[]

// exchangeKey names one exchange in the cache: the same agent token,
// resource, and scopes. The token is hashed, so the cache's keys hold
// nothing anyone could present.
func exchangeKey(subject, resource string, scopes []string) string {
	s := slices.Sorted(slices.Values(scopes))
	sum := sha256.Sum256([]byte(subject + "\n" + resource + "\n" +
		strings.Join(s, " ")))
	return hex.EncodeToString(sum[:])
}

func (b *Broker) cached(key string) (string, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	t, ok := b.cache[key]
	if !ok || !b.now().Before(t.expires) {
		return "", false
	}
	return t.token, true
}

func (b *Broker) store(key, token string, expires time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.cache == nil {
		b.cache = map[string]issued{}
	}
	now := b.now()
	for k, t := range b.cache { // drop the expired as we go
		if !now.Before(t.expires) {
			delete(b.cache, k)
		}
	}
	if now.Before(expires) {
		b.cache[key] = issued{token, expires}
	}
}

func (b *Broker) post(req *http.Request, into any) (int, error) {
	c := b.Client
	if c == nil {
		c = http.DefaultClient
	}
	resp, err := c.Do(req)
	if err != nil {
		return 0, fmt.Errorf("broker: %w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if err != nil {
		return 0, fmt.Errorf("broker: %w", err)
	}
	if err := json.Unmarshal(body, into); err != nil {
		return 0, fmt.Errorf("broker: token endpoint answered %s", resp.Status)
	}
	return resp.StatusCode, nil
}

func (b *Broker) now() time.Time {
	if b.Now != nil {
		return b.Now()
	}
	return time.Now()
}
