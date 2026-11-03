// Package authserver is a small OAuth 2.1 authorization server for
// tests and the demo: enough of one to show an MCP client and server
// doing the whole flow offline. It issues short-lived JWT access tokens
// (RFC 9068) signed with ES256, bound to the resource the client named
// (RFC 8707), and only through the authorization code grant with PKCE.
// It accepts pre-registered clients and clients identified by a Client
// ID Metadata Document. The signed-in user approves every request it
// is shown, so there is no login page; a real authorization server
// authenticates the user and asks for consent at that step.
//
// It is not for production: codes live in memory, there are no
// refresh tokens, and the metadata documents it fetches are trusted
// once their client_id and redirect URIs match.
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

	User     string        // the signed-in user who approves requests
	TokenTTL time.Duration // 0 means five minutes
	Now      func() time.Time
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
}

// A grant is what an authorization code stands for until it is
// redeemed, once.
type grant struct {
	client, redirect, challenge, resource string
	scopes                                []string
	user                                  string
	expires                               time.Time
}

// New returns an authorization server for cfg.
func New(cfg Config) (*Server, error) {
	if cfg.Issuer == "" || len(cfg.Resources) == 0 {
		return nil, errors.New("authserver: issuer and resources are required")
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.TokenTTL == 0 {
		cfg.TokenTTL = 5 * time.Minute
	}
	s := &Server{cfg: cfg, codes: map[string]grant{}}
	if err := s.Rotate(); err != nil {
		return nil, err
	}
	s.mux = http.NewServeMux()
	s.mux.HandleFunc("GET /.well-known/oauth-authorization-server", s.metadata)
	s.mux.HandleFunc("GET /authorize", s.authorize)
	s.mux.HandleFunc("POST /token", s.token)
	s.mux.HandleFunc("GET /jwks", s.jwks)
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
	writeJSON(w, http.StatusOK, map[string]any{
		"issuer":                                         s.cfg.Issuer,
		"authorization_endpoint":                         s.cfg.Issuer + "/authorize",
		"token_endpoint":                                 s.cfg.Issuer + "/token",
		"jwks_uri":                                       s.JWKSURL(),
		"response_types_supported":                       []string{"code"},
		"grant_types_supported":                          []string{"authorization_code"},
		"code_challenge_methods_supported":               []string{"S256"},
		"token_endpoint_auth_methods_supported":          []string{"none"},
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
	switch {
	case q.Get("response_type") != "code":
		fail("unsupported_response_type", "only code is supported")
	case q.Get("code_challenge_method") != "S256" ||
		q.Get("code_challenge") == "":
		fail("invalid_request", "PKCE with S256 is required")
	case !ok:
		fail("invalid_target", "unknown or missing resource") // RFC 8707
	case !allIn(scopes, known):
		fail("invalid_scope", "a scope this resource doesn't define")
	default:
		code := rand.Text()
		s.mu.Lock()
		s.codes[code] = grant{client: client, redirect: redirect,
			challenge: q.Get("code_challenge"), resource: resource,
			scopes: scopes, user: s.cfg.User,
			expires: s.cfg.Now().Add(time.Minute)}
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
	// A public client names itself in the form, or as the user in HTTP
	// Basic authentication with an empty password (RFC 6749, 2.3.1);
	// golang.org/x/oauth2 tries both.
	client := f.Get("client_id")
	if u, _, ok := r.BasicAuth(); ok {
		client, _ = url.QueryUnescape(u)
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
		tok, err := s.sign(g)
		if err != nil {
			tokenError(w, "server_error", "could not sign the token")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"access_token": tok, "token_type": "Bearer",
			"expires_in": int(s.cfg.TokenTTL / time.Second),
			"scope":      strings.Join(g.scopes, " ")})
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
	claims := jwt.Claims{Issuer: s.cfg.Issuer, Subject: g.user,
		Audience: jwt.Audience{g.resource}, ID: rand.Text(),
		IssuedAt: jwt.NewNumericDate(now), NotBefore: jwt.NewNumericDate(now),
		Expiry: jwt.NewNumericDate(now.Add(s.cfg.TokenTTL))}
	extra := struct {
		ClientID string `json:"client_id"`
		Scope    string `json:"scope"`
	}{g.client, strings.Join(g.scopes, " ")}
	tok, err := jwt.Signed(signer).Claims(claims).Claims(extra).Serialize()
	if err != nil {
		return "", fmt.Errorf("authserver: sign: %w", err)
	}
	return tok, nil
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
