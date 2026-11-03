package resource

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
	"github.com/modelcontextprotocol/go-sdk/auth"
)

// tag::verifier[]

// A Verifier checks the access tokens an MCP server receives: JWT
// access tokens (RFC 9068) signed by one authorization server, for
// this server only. The MCP SDK calls Verify for every request; what
// it checks is up to the server, and so is every mistake.
type Verifier struct {
	Issuer   string // the authorization server's issuer identifier
	Resource string // this server's canonical URI: the audience to expect
	JWKSURL  string // where the authorization server publishes its keys
	Client   *http.Client
	Leeway   time.Duration // clock skew allowed on exp, nbf, and iat
	Now      func() time.Time

	mu      sync.RWMutex
	keys    jose.JSONWebKeySet
	fetchMu sync.Mutex // one key fetch at a time
	fetched time.Time  // when the keys were last fetched
}

// end::verifier[]

// minRefetch spaces out key fetches, so a stream of tokens with
// made-up key IDs can't turn into a stream of requests to the
// authorization server.
const minRefetch = 30 * time.Second

// tag::verify[]

// Verify checks token and returns what the server may rely on: who the
// user is, what they granted, and until when. Every failure wraps
// auth.ErrInvalidToken, which the SDK answers with 401.
func (v *Verifier) Verify(ctx context.Context, token string,
	_ *http.Request) (*auth.TokenInfo, error) {
	if v.Issuer == "" || v.Resource == "" { // <1>
		return nil, errors.New("verifier: issuer or resource unset")
	}
	algs := []jose.SignatureAlgorithm{jose.ES256}
	tok, err := jwt.ParseSigned(token, algs) // <2>
	if err != nil {
		return nil, invalid("malformed, or not signed with ES256")
	}
	h := tok.Headers[0]
	typ, _ := h.ExtraHeaders[jose.HeaderType].(string)
	if typ != "at+jwt" && typ != "application/at+jwt" { // <3>
		return nil, invalid("not a JWT access token")
	}
	key, err := v.key(ctx, h.KeyID) // <4>
	if err != nil {
		return nil, err
	}
	var std jwt.Claims
	var ext struct {
		Scope    string `json:"scope"`
		ClientID string `json:"client_id"`
		Act      *actor `json:"act"`
	}
	if err := tok.Claims(key, &std, &ext); err != nil {
		return nil, invalid("bad signature")
	}
	if std.Expiry == nil || std.Subject == "" { // <5>
		return nil, invalid("no expiry or no subject")
	}
	err = std.ValidateWithLeeway(jwt.Expected{Issuer: v.Issuer, // <6>
		AnyAudience: jwt.Audience{v.Resource}, Time: v.now()}, v.Leeway)
	if err != nil {
		return nil, invalid(claimError(err))
	}
	return &auth.TokenInfo{Scopes: strings.Fields(ext.Scope),
		Expiration: std.Expiry.Time(), UserID: std.Subject, // <7>
		Extra: map[string]any{"client_id": ext.ClientID,
			"actors": ext.Act.chain()}}, nil
}

// end::verify[]

// An actor is a token's act claim (RFC 8693, section 4.1): who is
// acting for the subject, and inside it, who acted before them.
type actor struct {
	Sub string `json:"sub"`
	Act *actor `json:"act"`
}

// chain lists the actors, the current one first. A token the user's
// own client holds has none.
func (a *actor) chain() []string {
	var c []string
	for ; a != nil; a = a.Act {
		c = append(c, a.Sub)
	}
	return c
}

// tag::key[]

// key returns the public key with ID kid, fetching the authorization
// server's key set again when kid is new: that is how a rotated key
// arrives. The fast path takes only a read lock.
func (v *Verifier) key(ctx context.Context, kid string) (any, error) {
	if kid == "" {
		return nil, invalid("no key ID")
	}
	if k, ok := v.cached(kid); ok {
		return k, nil
	}
	v.fetchMu.Lock()
	defer v.fetchMu.Unlock()
	if k, ok := v.cached(kid); ok { // fetched while we waited
		return k, nil
	}
	if v.now().Sub(v.fetched) < minRefetch {
		return nil, invalid("unknown key ID")
	}
	set, err := v.fetchKeys(ctx)
	if err != nil {
		return nil, err // a 500: not the token's fault
	}
	v.mu.Lock()
	v.keys, v.fetched = set, v.now()
	v.mu.Unlock()
	if k, ok := v.cached(kid); ok {
		return k, nil
	}
	return nil, invalid("unknown key ID")
}

// end::key[]

func (v *Verifier) cached(kid string) (any, bool) {
	v.mu.RLock()
	defer v.mu.RUnlock()
	if ks := v.keys.Key(kid); len(ks) == 1 && ks[0].Use != "enc" {
		return ks[0].Key, true
	}
	return nil, false
}

func (v *Verifier) fetchKeys(ctx context.Context) (jose.JSONWebKeySet, error) {
	var set jose.JSONWebKeySet
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, v.JWKSURL, nil)
	if err != nil {
		return set, fmt.Errorf("verifier: fetch keys: %w", err)
	}
	c := v.Client
	if c == nil {
		c = http.DefaultClient
	}
	resp, err := c.Do(req)
	if err != nil {
		return set, fmt.Errorf("verifier: fetch keys: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return set, fmt.Errorf("verifier: fetch keys: %s", resp.Status)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return set, fmt.Errorf("verifier: fetch keys: %w", err)
	}
	if err := json.Unmarshal(b, &set); err != nil {
		return set, fmt.Errorf("verifier: fetch keys: %w", err)
	}
	return set, nil
}

// claimError says why a token's claims failed, in words for the
// client rather than the library's.
func claimError(err error) string {
	switch {
	case errors.Is(err, jwt.ErrInvalidAudience):
		return "issued for another resource"
	case errors.Is(err, jwt.ErrInvalidIssuer):
		return "issued by another authorization server"
	case errors.Is(err, jwt.ErrExpired):
		return "expired"
	case errors.Is(err, jwt.ErrNotValidYet), errors.Is(err, jwt.ErrIssuedInTheFuture):
		return "not valid yet"
	}
	return "claims don't validate"
}

func (v *Verifier) now() time.Time {
	if v.Now != nil {
		return v.Now()
	}
	return time.Now()
}

// invalid is a token the server refuses, with a reason that is safe to
// show: it never includes the token.
func invalid(why string) error {
	return fmt.Errorf("%w: %s", auth.ErrInvalidToken, why)
}
