// Package agentweb is an agent service that people use from a browser.
// It signs them in with OpenID Connect, keeps every token on the server
// and gives the browser only a session cookie (the backend-for-frontend
// pattern of RFC 10017), lets them connect accounts at other services,
// and calls those services from the agent's tools with each user's own
// credentials, which it stores encrypted and refreshes as they expire.
package agentweb

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"errors"
	"fmt"
	"html"
	"net/http"
	"net/url"
	"sync"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"
	"golang.org/x/sync/singleflight"
)

// tag::config[]

// Config describes an agent service.
type Config struct {
	BaseURL string // where browsers reach the service: https://agent.example.com

	// The identity provider users sign in with, and the service's
	// client there: a confidential client, since the secret never
	// leaves the server.
	Issuer, ClientID, ClientSecret string

	Providers map[string]Provider // services users can connect, by name
	Vault     *Vault
	Tools     map[string]Tool // the agent's tools, by name
	Model     Model

	Client *http.Client // for every request the service makes
	Now    func() time.Time
}

// A Provider is a service whose API the agent's tools call, once a user
// connects an account there.
type Provider struct {
	Issuer                       string // its authorization server
	AuthURL, TokenURL, RevokeURL string
	ClientID, ClientSecret       string
	Resource                     string   // its API, as a resource indicator (RFC 8707)
	Scopes                       []string // what the tools need, and offline_access

	// SendsIss says the authorization server puts iss in its answers
	// (RFC 9207), as its metadata's
	// authorization_response_iss_parameter_supported says: answers
	// without it are then refused.
	SendsIss bool
}

// end::config[]

// A Model stands in for the agent's model: given what the user asked,
// it picks a tool and its arguments.
type Model func(question string) (tool string, args []byte)

// A Tool is one of the agent's tools. user is the person the run is
// for, from the signed-in session; the model chooses the tool and its
// arguments, and never who it runs as.
type Tool func(ctx context.Context, s *Service, user string, args []byte) (string, error)

// Service is an agent service; it is an http.Handler.
type Service struct {
	cfg    Config
	ids    *oidc.IDTokenVerifier
	idpIss bool // the identity provider sends iss in its answers
	signIn oauth2.Config
	mux    *http.ServeMux

	mu       sync.Mutex
	sessions map[string]*session
	pending  map[string]*pending
	flight   singleflight.Group // refreshes in progress, by user and provider
}

const (
	sessionCookie = "__Host-Http-session"
	loginCookie   = "__Host-Http-login"
	idleTimeout   = 30 * time.Minute
	maxSession    = 12 * time.Hour
)

// New returns an agent service for c. It reads the identity provider's
// OpenID Connect discovery document, which must name c.Issuer exactly.
func New(c Config) (*Service, error) {
	if c.Now == nil {
		c.Now = time.Now
	}
	if c.Client == nil {
		c.Client = http.DefaultClient
	}
	ctx := oidc.ClientContext(context.Background(), c.Client)
	p, err := oidc.NewProvider(ctx, c.Issuer)
	if err != nil {
		return nil, fmt.Errorf("agentweb: %w", err)
	}
	s := &Service{cfg: c, sessions: map[string]*session{},
		pending: map[string]*pending{}, mux: http.NewServeMux()}
	var meta struct {
		Iss bool `json:"authorization_response_iss_parameter_supported"`
	}
	if err := p.Claims(&meta); err != nil {
		return nil, fmt.Errorf("agentweb: %w", err)
	}
	s.idpIss = meta.Iss
	s.ids = p.Verifier(&oidc.Config{ClientID: c.ClientID,
		SupportedSigningAlgs: []string{oidc.ES256}, Now: c.Now})
	end := p.Endpoint()
	end.AuthStyle = oauth2.AuthStyleInHeader
	s.signIn = oauth2.Config{ClientID: c.ClientID, ClientSecret: c.ClientSecret,
		Endpoint: end, RedirectURL: c.BaseURL + "/callback",
		Scopes: []string{oidc.ScopeOpenID, "email"}}
	s.mux.HandleFunc("GET /{$}", s.home)
	s.mux.HandleFunc("GET /login", s.startLogin)
	s.mux.HandleFunc("GET /callback", s.finishLogin)
	s.mux.HandleFunc("POST /logout", s.signedIn(s.logout))
	s.mux.HandleFunc("POST /ask", s.signedIn(s.ask))
	s.mux.HandleFunc("POST /connect/{provider}", s.signedIn(s.startConnect))
	s.mux.HandleFunc("GET /connect/{provider}/callback", s.signedIn(s.finishConnect))
	s.mux.HandleFunc("POST /connect/{provider}/disconnect", s.signedIn(s.disconnect))
	return s, nil
}

func (s *Service) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mux.ServeHTTP(w, r)
}

// A pending is a sign-in or a connection in progress, between the
// redirect to an authorization server and the redirect back. Its ID is
// in a cookie, so only the browser that started it can finish it.
type pending struct {
	state, nonce, verifier string
	provider               string // "" for signing in
	user                   string // who is connecting, for a connection
	expires                time.Time
}

// tag::login[]

// startLogin sends the browser to the identity provider. state ties the
// answer to this browser, nonce ties the ID token to this sign-in, and
// the PKCE verifier ties the code to this server: a code stolen on its
// way back is useless without it.
func (s *Service) startLogin(w http.ResponseWriter, r *http.Request) {
	p := s.remember(w, &pending{state: rand.Text(), nonce: rand.Text(),
		verifier: oauth2.GenerateVerifier()})
	u := s.signIn.AuthCodeURL(p.state, oidc.Nonce(p.nonce),
		oauth2.S256ChallengeOption(p.verifier))
	http.Redirect(w, r, u, http.StatusFound)
}

// end::login[]

// tag::callback[]

// finishLogin takes the identity provider's answer: it checks the answer
// belongs to the sign-in this browser started, redeems the code, checks
// the ID token, and starts a session.
func (s *Service) finishLogin(w http.ResponseWriter, r *http.Request) {
	p, err := s.recall(w, r, "", s.cfg.Issuer, s.idpIss) // <1>
	if err != nil {
		http.Error(w, "sign-in failed: "+err.Error(), http.StatusBadRequest)
		return
	}
	ctx := oidc.ClientContext(r.Context(), s.cfg.Client)
	tok, err := s.signIn.Exchange(ctx, r.URL.Query().Get("code"),
		oauth2.VerifierOption(p.verifier)) // <2>
	if err != nil {
		http.Error(w, "sign-in failed: the code was refused", http.StatusBadRequest)
		return
	}
	raw, _ := tok.Extra("id_token").(string)
	id, err := s.ids.Verify(ctx, raw) // <3>
	if err != nil {
		http.Error(w, "sign-in failed: bad ID token", http.StatusBadRequest)
		return
	}
	var claims struct {
		Email    string `json:"email"`
		Verified bool   `json:"email_verified"`
		AZP      string `json:"azp"`
	}
	switch {
	case id.Claims(&claims) != nil:
		err = errors.New("unreadable claims")
	case subtle.ConstantTimeCompare([]byte(id.Nonce), []byte(p.nonce)) != 1: // <4>
		err = errors.New("the ID token is from another sign-in")
	case claims.AZP != "" && claims.AZP != s.cfg.ClientID:
		err = errors.New("the ID token was issued to another client")
	}
	if err != nil {
		http.Error(w, "sign-in failed: "+err.Error(), http.StatusBadRequest)
		return
	}
	s.startSession(w, id.Subject, claims.Email) // <5>
	// A page, not a redirect: a session cookie with SameSite=Strict
	// isn't sent on a redirect that began at another site, so the
	// browser moves on from here, a navigation this site starts.
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	fmt.Fprint(w, `<!doctype html><meta http-equiv="refresh" content="0;url=/">`)
}

// end::callback[]

// tag::recall[]

// remember stores p and gives this browser a cookie naming it. The
// cookie is SameSite=Lax: it must come back on the authorization
// server's redirect, which another site starts.
func (s *Service) remember(w http.ResponseWriter, p *pending) *pending {
	id := rand.Text()
	p.expires = s.cfg.Now().Add(10 * time.Minute)
	s.mu.Lock()
	s.pending[id] = p
	s.mu.Unlock()
	http.SetCookie(w, &http.Cookie{Name: loginCookie, Value: id, Path: "/",
		MaxAge: 600, Secure: true, HttpOnly: true, SameSite: http.SameSiteLaxMode})
	return p
}

// recall takes the flow this browser started, once, and checks the
// answer belongs to it: the same state, from the authorization server
// it was sent to, and not an error. An iss in the answer must name that
// server (RFC 9207), and when the server says it always sends one, an
// answer without one is refused.
func (s *Service) recall(w http.ResponseWriter, r *http.Request,
	provider, issuer string, sendsIss bool) (*pending, error) {
	c, err := r.Cookie(loginCookie)
	if err != nil {
		return nil, errors.New("this browser started no sign-in")
	}
	s.mu.Lock()
	p := s.pending[c.Value]
	delete(s.pending, c.Value) // one answer per flow
	s.mu.Unlock()
	http.SetCookie(w, &http.Cookie{Name: loginCookie, Path: "/", MaxAge: -1,
		Secure: true, HttpOnly: true, SameSite: http.SameSiteLaxMode})
	q := r.URL.Query()
	switch {
	case p == nil || p.provider != provider || s.cfg.Now().After(p.expires):
		return nil, errors.New("unknown or expired")
	case subtle.ConstantTimeCompare([]byte(q.Get("state")), []byte(p.state)) != 1:
		return nil, errors.New("the state doesn't match")
	case (sendsIss || q.Has("iss")) && q.Get("iss") != issuer:
		return nil, errors.New("the answer came from another authorization server")
	case q.Get("error") != "":
		return nil, fmt.Errorf("the authorization server said %s", q.Get("error"))
	}
	return p, nil
}

// end::recall[]

// tag::session[]

// A session is a signed-in browser. The browser holds only its ID.
type session struct {
	user, email   string
	started, seen time.Time
}

// startSession signs the browser in as user. Every sign-in gets a new
// session ID, never one the browser brought with it, so an attacker who
// planted a session ID before sign-in doesn't share the session after.
func (s *Service) startSession(w http.ResponseWriter, user, email string) {
	id, now := rand.Text(), s.cfg.Now()
	s.mu.Lock()
	s.sessions[id] = &session{user: user, email: email, started: now, seen: now}
	s.mu.Unlock()
	http.SetCookie(w, &http.Cookie{Name: sessionCookie, Value: id, Path: "/",
		Secure: true, HttpOnly: true, SameSite: http.SameSiteStrictMode})
}

// session returns the browser's session, if it has one that hasn't been
// idle for 30 minutes or open for 12 hours.
func (s *Service) session(r *http.Request) (*session, string) {
	c, err := r.Cookie(sessionCookie)
	if err != nil {
		return nil, ""
	}
	now := s.cfg.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	ss := s.sessions[c.Value]
	if ss == nil || now.Sub(ss.seen) > idleTimeout || now.Sub(ss.started) > maxSession {
		delete(s.sessions, c.Value)
		return nil, ""
	}
	ss.seen = now
	return ss, c.Value
}

// signedIn wraps a handler that needs a session. A request that
// changes something must also come from the service's own pages: a
// browser sends Origin on every POST, and another site can't set it
// to this one.
func (s *Service) signedIn(h func(http.ResponseWriter, *http.Request,
	*session)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ss, _ := s.session(r)
		if ss == nil {
			http.Error(w, "sign in first", http.StatusUnauthorized)
			return
		}
		if r.Method == http.MethodPost && r.Header.Get("Origin") != s.origin() {
			http.Error(w, "cross-site request refused", http.StatusForbidden)
			return
		}
		h(w, r, ss)
	}
}

// end::session[]

func (s *Service) origin() string {
	u, err := url.Parse(s.cfg.BaseURL)
	if err != nil {
		return ""
	}
	return u.Scheme + "://" + u.Host
}

func (s *Service) home(w http.ResponseWriter, r *http.Request) {
	ss, _ := s.session(r)
	if ss == nil {
		http.Redirect(w, r, "/login", http.StatusFound)
		return
	}
	fmt.Fprintf(w, "signed in as %s\n", html.EscapeString(ss.email))
}

// logout ends the session on the server, which is what makes it end:
// clearing the cookie alone would leave a copy of it working.
func (s *Service) logout(w http.ResponseWriter, r *http.Request, _ *session) {
	_, id := s.session(r)
	s.mu.Lock()
	delete(s.sessions, id)
	s.mu.Unlock()
	http.SetCookie(w, &http.Cookie{Name: sessionCookie, Path: "/", MaxAge: -1,
		Secure: true, HttpOnly: true, SameSite: http.SameSiteStrictMode})
	w.WriteHeader(http.StatusNoContent)
}
