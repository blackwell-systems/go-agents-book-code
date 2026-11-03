// Package authserver is a small OAuth 2.1 authorization server for
// tests and the demo: enough of one to show an MCP client and server
// doing the whole flow offline. It issues short-lived JWT access tokens
// (RFC 9068) signed with ES256, bound to the resource the client named
// (RFC 8707), through the authorization code grant with PKCE. It
// accepts pre-registered clients, public or confidential, and clients
// identified by a Client ID Metadata Document. It is also an OpenID
// Connect provider (ID tokens, discovery, userinfo), issues refresh
// tokens that rotate on every use and revoke their whole family when
// one is reused, revokes them on request (RFC 7009), and does token
// exchange (RFC 8693) for a gateway. The signed-in user approves every
// request it is shown, so there is no login or consent page; a real
// authorization server authenticates the user and asks for consent at
// that step.
//
// It is not for production: everything lives in memory, and the
// metadata documents it fetches are trusted once their client_id and
// redirect URIs match.
package authserver

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
)

// Config describes an authorization server.
type Config struct {
	Issuer string // its issuer identifier, such as http://127.0.0.1:8080

	// Resources lists the protected resources it issues tokens for, by
	// canonical URI, with the scopes each one defines.
	Resources map[string][]string

	// Clients lists pre-registered clients: client_id to the redirect
	// URIs registered for it.
	Clients map[string][]string

	// MetadataClient fetches Client ID Metadata Documents. Nil means
	// the server accepts pre-registered clients only.
	MetadataClient *http.Client

	// Secrets holds the secrets of confidential clients, by client_id.
	// A client with a secret must authenticate at the token endpoint.
	Secrets map[string]string

	// Exchangers lists the confidential clients, such as a gateway,
	// allowed to exchange a token they received for one issued for a
	// service behind them (RFC 8693).
	Exchangers map[string]Exchanger

	User     string        // the signed-in user who approves requests
	TokenTTL time.Duration // 0 means five minutes
	Now      func() time.Time

	// SignedIn names the user signed in at this server for a request,
	// standing in for its login page: a demo reads it from a cookie.
	// Nil means User.
	SignedIn func(*http.Request) string
}

// An Exchanger is a confidential client allowed to use token
// exchange: it authenticates with Secret, and may exchange a token
// issued for From, its own resource, for a token issued for one of To.
type Exchanger struct {
	Secret string
	From   string
	To     []string
}

// Server is an authorization server; it is an http.Handler.
type Server struct {
	cfg Config
	mux *http.ServeMux

	mu    sync.Mutex
	key   *ecdsa.PrivateKey
	kid   string
	codes map[string]grant
	n     int // keys made so far, for key IDs

	refresh map[string]*refreshToken // by token
	revoked map[string]bool          // refresh token families revoked
}

// A grant is what an authorization code stands for until it is
// redeemed, once.
type grant struct {
	client, redirect, challenge, resource string
	scopes                                []string
	user                                  string
	actors                                []string // who acts for user, current first (RFC 8693)
	expires                               time.Time
	nonce                                 string    // OpenID Connect: echoed in the ID token
	authTime                              time.Time // when the user signed in
}

// New returns an authorization server for cfg.
func New(cfg Config) (*Server, error) {
	if cfg.Issuer == "" {
		return nil, errors.New("authserver: an issuer is required")
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.TokenTTL == 0 {
		cfg.TokenTTL = 5 * time.Minute
	}
	s := &Server{cfg: cfg, codes: map[string]grant{},
		refresh: map[string]*refreshToken{}, revoked: map[string]bool{}}
	if err := s.Rotate(); err != nil {
		return nil, err
	}
	s.mux = http.NewServeMux()
	s.mux.HandleFunc("GET /.well-known/oauth-authorization-server", s.metadata)
	s.mux.HandleFunc("GET /authorize", s.authorize)
	s.mux.HandleFunc("POST /token", s.token)
	s.mux.HandleFunc("GET /jwks", s.jwks)
	s.mux.HandleFunc("GET /.well-known/openid-configuration", s.metadata)
	s.mux.HandleFunc("GET /userinfo", s.userinfo)
	s.mux.HandleFunc("POST /revoke", s.revoke)
	return s, nil
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mux.ServeHTTP(w, r)
}

// JWKSURL is where the server publishes its signing keys.
func (s *Server) JWKSURL() string { return s.cfg.Issuer + "/jwks" }

// Rotate replaces the signing key with a new one under a new key ID.
// Tokens signed with the old key stop verifying once a resource server
// fetches the new key set.
func (s *Server) Rotate() error {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return fmt.Errorf("authserver: generate key: %w", err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.n++
	s.key, s.kid = key, fmt.Sprintf("key-%d", s.n)
	return nil
}

// metadata serves RFC 8414 authorization server metadata, with what an
// MCP client checks for: PKCE with S256, Client ID Metadata Document
// support, and the iss parameter in authorization responses (RFC 9207).
func (s *Server) metadata(w http.ResponseWriter, _ *http.Request) {
	var scopes []string
	for _, ss := range s.cfg.Resources {
		scopes = append(scopes, ss...)
	}
	slices.Sort(scopes)
	scopes = append(scopes, oidcScopes...)
	slices.Sort(scopes)
	grants := []string{"authorization_code", "refresh_token"}
	auths := []string{"none", "client_secret_basic", "client_secret_post"}
	if len(s.cfg.Exchangers) > 0 {
		grants = append(grants, tokenExchange)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"userinfo_endpoint":                              s.cfg.Issuer + "/userinfo",
		"revocation_endpoint":                            s.cfg.Issuer + "/revoke",
		"id_token_signing_alg_values_supported":          []string{"ES256"},
		"subject_types_supported":                        []string{"public"},
		"issuer":                                         s.cfg.Issuer,
		"authorization_endpoint":                         s.cfg.Issuer + "/authorize",
		"token_endpoint":                                 s.cfg.Issuer + "/token",
		"jwks_uri":                                       s.JWKSURL(),
		"response_types_supported":                       []string{"code"},
		"grant_types_supported":                          grants,
		"code_challenge_methods_supported":               []string{"S256"},
		"token_endpoint_auth_methods_supported":          auths,
		"scopes_supported":                               slices.Compact(scopes),
		"client_id_metadata_document_supported":          s.cfg.MetadataClient != nil,
		"authorization_response_iss_parameter_supported": true,
	})
}

// authorize handles an authorization request. Until the redirect URI
// is known to belong to the client, errors are shown to the user and
// never redirected, so the endpoint can't be made an open redirector.
func (s *Server) authorize(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	client, redirect := q.Get("client_id"), q.Get("redirect_uri")
	if err := s.checkClient(r.Context(), client, redirect); err != nil {
		http.Error(w, "invalid_client: "+err.Error(), http.StatusBadRequest)
		return
	}
	fail := func(code, desc string) {
		redirectTo(w, r, redirect, url.Values{"error": {code},
			"error_description": {desc}, "state": {q.Get("state")}},
			s.cfg.Issuer)
	}
	resource := q.Get("resource")
	known, ok := s.cfg.Resources[resource]
	scopes := strings.Fields(q.Get("scope"))
	if resource == "" && slices.Contains(scopes, "openid") {
		ok = true // signing in: the access token is for userinfo
	}
	switch {
	case q.Get("response_type") != "code":
		fail("unsupported_response_type", "only code is supported")
	case q.Get("code_challenge_method") != "S256" ||
		q.Get("code_challenge") == "":
		fail("invalid_request", "PKCE with S256 is required")
	case !ok:
		fail("invalid_target", "unknown or missing resource") // RFC 8707
	case !allIn(apiScopes(scopes), known):
		fail("invalid_scope", "a scope this resource doesn't define")
	case s.signedIn(r) == "":
		fail("login_required", "no one is signed in")
	default:
		code := rand.Text()
		s.mu.Lock()
		s.codes[code] = grant{client: client, redirect: redirect,
			challenge: q.Get("code_challenge"), resource: resource,
			scopes: scopes, user: s.signedIn(r), nonce: q.Get("nonce"),
			authTime: s.cfg.Now(), expires: s.cfg.Now().Add(time.Minute)}
		s.mu.Unlock()
		redirectTo(w, r, redirect, url.Values{"code": {code},
			"state": {q.Get("state")}}, s.cfg.Issuer)
	}
}

// checkClient checks that redirect is registered for client, either in
// the server's list or in the client's metadata document.
func (s *Server) checkClient(ctx context.Context, client, redirect string) error {
	if uris, ok := s.cfg.Clients[client]; ok {
		if !slices.Contains(uris, redirect) {
			return errors.New("redirect_uri not registered")
		}
		return nil
	}
	u, err := url.Parse(client)
	if err != nil || u.Scheme != "https" || u.Path == "" || u.Path == "/" ||
		s.cfg.MetadataClient == nil {
		return errors.New("unknown client")
	}
	doc, err := s.fetchClient(ctx, client)
	if err != nil {
		return err
	}
	if doc.ClientID != client { // the document must name its own URL
		return errors.New("metadata client_id doesn't match its URL")
	}
	if !slices.Contains(doc.RedirectURIs, redirect) {
		return errors.New("redirect_uri not in the client's metadata")
	}
	return nil
}

type clientDoc struct {
	ClientID     string   `json:"client_id"`
	ClientName   string   `json:"client_name"`
	RedirectURIs []string `json:"redirect_uris"`
}

func (s *Server) fetchClient(ctx context.Context, client string) (clientDoc, error) {
	var doc clientDoc
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, client, nil)
	if err != nil {
		return doc, fmt.Errorf("client metadata: %w", err)
	}
	resp, err := s.cfg.MetadataClient.Do(req)
	if err != nil {
		return doc, fmt.Errorf("client metadata: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return doc, fmt.Errorf("client metadata: %s", resp.Status)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if err != nil {
		return doc, fmt.Errorf("client metadata: %w", err)
	}
	if err := json.Unmarshal(b, &doc); err != nil {
		return doc, fmt.Errorf("client metadata: %w", err)
	}
	return doc, nil
}

// token redeems an authorization code, once, for an access token bound
// to the resource the code was issued for.
func (s *Server) token(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	if err := r.ParseForm(); err != nil {
		tokenError(w, "invalid_request", "a form body is required")
		return
	}
	f := r.PostForm
	switch f.Get("grant_type") {
	case tokenExchange:
		s.exchange(w, r)
		return
	case "refresh_token":
		s.refreshGrant(w, r)
		return
	}
	client, ok := s.authenticate(w, r)
	if !ok {
		return
	}
	s.mu.Lock()
	g, ok := s.codes[f.Get("code")]
	delete(s.codes, f.Get("code")) // a code is good for one try only
	s.mu.Unlock()
	switch {
	case f.Get("grant_type") != "authorization_code":
		tokenError(w, "unsupported_grant_type", "authorization_code only")
	case !ok || s.cfg.Now().After(g.expires):
		tokenError(w, "invalid_grant", "unknown, used, or expired code")
	case client != g.client ||
		f.Get("redirect_uri") != g.redirect:
		tokenError(w, "invalid_grant", "code issued to another client")
	case !pkceMatches(f.Get("code_verifier"), g.challenge):
		tokenError(w, "invalid_grant", "code_verifier doesn't match")
	case f.Get("resource") != g.resource:
		tokenError(w, "invalid_target", "resource differs from the request")
	default:
		g.expires = time.Time{} // the code's expiry, not the token's
		s.issue(w, g, "")
	}
}

// pkceMatches reports whether verifier hashes to challenge (RFC 7636,
// S256), comparing in constant time.
func pkceMatches(verifier, challenge string) bool {
	sum := sha256.Sum256([]byte(verifier))
	got := base64.RawURLEncoding.EncodeToString(sum[:])
	return verifier != "" &&
		subtle.ConstantTimeCompare([]byte(got), []byte(challenge)) == 1
}

// sign issues an RFC 9068 JWT access token for g.
func (s *Server) sign(g grant) (string, error) {
	s.mu.Lock()
	key, kid := s.key, s.kid
	s.mu.Unlock()
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.ES256,
		Key: jose.JSONWebKey{Key: key, KeyID: kid}},
		(&jose.SignerOptions{}).WithType("at+jwt"))
	if err != nil {
		return "", fmt.Errorf("authserver: signer: %w", err)
	}
	now := s.cfg.Now()
	aud := g.resource
	if aud == "" {
		aud = s.cfg.Issuer + "/userinfo" // a sign-in's access token
	}
	claims := jwt.Claims{Issuer: s.cfg.Issuer, Subject: g.user,
		Audience: jwt.Audience{aud}, ID: rand.Text(),
		IssuedAt: jwt.NewNumericDate(now), NotBefore: jwt.NewNumericDate(now),
		Expiry: jwt.NewNumericDate(now.Add(s.cfg.TokenTTL))}
	exp := now.Add(s.cfg.TokenTTL)
	if !g.expires.IsZero() && g.expires.Before(exp) {
		exp = g.expires // an exchanged token outlives nothing it came from
	}
	claims.Expiry = jwt.NewNumericDate(exp)
	extra := struct {
		ClientID string `json:"client_id"`
		Scope    string `json:"scope"`
		Act      *actor `json:"act,omitempty"`
	}{ClientID: g.client, Scope: strings.Join(g.scopes, " ")}
	for _, a := range slices.Backward(g.actors) {
		extra.Act = &actor{Sub: a, Act: extra.Act}
	}
	tok, err := jwt.Signed(signer).Claims(claims).Claims(extra).Serialize()
	if err != nil {
		return "", fmt.Errorf("authserver: sign: %w", err)
	}
	return tok, nil
}

// An actor is an act claim: the current actor, and the one before.
type actor struct {
	Sub string `json:"sub"`
	Act *actor `json:"act,omitempty"`
}

const (
	tokenExchange   = "urn:ietf:params:oauth:grant-type:token-exchange"
	accessTokenType = "urn:ietf:params:oauth:token-type:access_token"
)

// exchange handles an RFC 8693 token exchange: a confidential client
// sends a token issued for it and gets one issued for a service it
// fronts, for the same user, with itself recorded as the actor and the
// subject token's client as the actor before it. A real
// authorization server would also check that the user consented to, or
// policy grants, the scopes asked for.
func (s *Server) exchange(w http.ResponseWriter, r *http.Request) {
	f := r.PostForm
	id, secret, ok := r.BasicAuth()
	if ok {
		id, _ = url.QueryUnescape(id)
		secret, _ = url.QueryUnescape(secret)
	} else {
		id, secret = f.Get("client_id"), f.Get("client_secret")
	}
	ex, known := s.cfg.Exchangers[id]
	if !known || secret == "" ||
		subtle.ConstantTimeCompare([]byte(secret), []byte(ex.Secret)) != 1 {
		w.Header().Set("WWW-Authenticate", `Basic realm="token"`)
		writeJSON(w, http.StatusUnauthorized, map[string]string{
			"error": "invalid_client", "error_description": "unknown client"})
		return
	}
	resource := f.Get("resource")
	scopes := strings.Fields(f.Get("scope"))
	sub, err := s.subject(f.Get("subject_token"), ex.From)
	switch {
	case f.Get("subject_token_type") != accessTokenType:
		tokenError(w, "invalid_request", "subject_token_type must be an access token")
	case err != nil:
		tokenError(w, "invalid_grant", err.Error())
	case !slices.Contains(ex.To, resource) || s.cfg.Resources[resource] == nil:
		tokenError(w, "invalid_target", "not a resource this client may reach")
	case !allIn(scopes, s.cfg.Resources[resource]):
		tokenError(w, "invalid_scope", "a scope this resource doesn't define")
	default:
		tok, err := s.sign(grant{client: id, resource: resource,
			scopes: scopes, user: sub.user, expires: sub.expires,
			actors: append([]string{id}, sub.actors...)})
		if err != nil {
			tokenError(w, "server_error", "could not sign the token")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"access_token": tok, "issued_token_type": accessTokenType,
			"token_type": "Bearer",
			"expires_in": int(sub.expires.Sub(s.cfg.Now()) / time.Second),
			"scope":      strings.Join(scopes, " ")})
	}
}

// A subjectToken is what exchange takes from the token it was sent.
type subjectToken struct {
	user    string
	actors  []string // its client, then any actors it already names
	expires time.Time
}

// subject checks a subject token: one this server signed, unexpired,
// issued for audience.
func (s *Server) subject(token, audience string) (subjectToken, error) {
	var st subjectToken
	tok, err := jwt.ParseSigned(token, []jose.SignatureAlgorithm{jose.ES256})
	if err != nil || len(tok.Headers) != 1 {
		return st, errors.New("subject token is malformed")
	}
	s.mu.Lock()
	key, kid := s.key, s.kid
	s.mu.Unlock()
	var c jwt.Claims
	var ext struct {
		ClientID string `json:"client_id"`
		Act      *actor `json:"act"`
	}
	if tok.Headers[0].KeyID != kid ||
		tok.Claims(&key.PublicKey, &c, &ext) != nil {
		return st, errors.New("subject token not signed by this server")
	}
	err = c.Validate(jwt.Expected{Issuer: s.cfg.Issuer,
		AnyAudience: jwt.Audience{audience}, Time: s.cfg.Now()})
	if err != nil || c.Expiry == nil || c.Subject == "" {
		return st, errors.New("subject token not valid for this exchange")
	}
	st = subjectToken{user: c.Subject, expires: c.Expiry.Time(),
		actors: []string{ext.ClientID}}
	for a := ext.Act; a != nil; a = a.Act {
		st.actors = append(st.actors, a.Sub)
	}
	return st, nil
}

// Mint issues an access token directly, skipping the authorization
// code flow, for tests and demos that start where the flow ends: user
// has authorized client to call resource with scopes.
func (s *Server) Mint(user, client, resource string, scopes []string) (string, error) {
	return s.sign(grant{client: client, resource: resource,
		scopes: scopes, user: user})
}

// jwks publishes the current public signing key.
func (s *Server) jwks(w http.ResponseWriter, _ *http.Request) {
	s.mu.Lock()
	set := jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{
		Key: &s.key.PublicKey, KeyID: s.kid, Algorithm: "ES256", Use: "sig"}}}
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, set)
}

func redirectTo(w http.ResponseWriter, r *http.Request, to string,
	q url.Values, iss string) {
	u, _ := url.Parse(to) // checked against the registration already
	v := u.Query()
	maps.Copy(v, q)
	v.Set("iss", iss) // RFC 9207: say who is answering
	u.RawQuery = v.Encode()
	http.Redirect(w, r, u.String(), http.StatusFound)
}

func tokenError(w http.ResponseWriter, code, desc string) {
	writeJSON(w, http.StatusBadRequest,
		map[string]string{"error": code, "error_description": desc})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.MarshalWrite(w, v)
}

func allIn(have, allowed []string) bool {
	for _, s := range have {
		if !slices.Contains(allowed, s) {
			return false
		}
	}
	return true
}
