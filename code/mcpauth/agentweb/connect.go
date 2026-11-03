package agentweb

import (
	"context"
	"crypto/rand"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"
)

func (p Provider) oauth(redirect string) *oauth2.Config {
	return &oauth2.Config{ClientID: p.ClientID, ClientSecret: p.ClientSecret,
		Endpoint: oauth2.Endpoint{AuthURL: p.AuthURL, TokenURL: p.TokenURL,
			AuthStyle: oauth2.AuthStyleInHeader},
		RedirectURL: redirect, Scopes: p.Scopes}
}

func (s *Service) provider(r *http.Request) (string, Provider, bool) {
	name := r.PathValue("provider")
	p, ok := s.cfg.Providers[name]
	return name, p, ok
}

func (s *Service) callbackURL(name string) string {
	return s.cfg.BaseURL + "/connect/" + name + "/callback"
}

// tag::connect[]

// startConnect sends a signed-in user to a provider to grant the agent
// access to their account there, asking for the scopes the tools need
// and offline_access, for a refresh token: the agent works when the
// user isn't there to sign in again.
func (s *Service) startConnect(w http.ResponseWriter, r *http.Request, ss *session) {
	name, prov, ok := s.provider(r)
	if !ok {
		http.NotFound(w, r)
		return
	}
	p := s.remember(w, &pending{state: rand.Text(),
		verifier: oauth2.GenerateVerifier(), provider: name, user: ss.user})
	u := prov.oauth(s.callbackURL(name)).AuthCodeURL(p.state,
		oauth2.S256ChallengeOption(p.verifier),
		oauth2.SetAuthURLParam("resource", prov.Resource))
	http.Redirect(w, r, u, http.StatusSeeOther)
}

// finishConnect redeems the provider's code and stores the credential
// under the user who started the connection, who must be the one
// signed in now.
func (s *Service) finishConnect(w http.ResponseWriter, r *http.Request, ss *session) {
	name, prov, ok := s.provider(r)
	if !ok {
		http.NotFound(w, r)
		return
	}
	p, err := s.recall(w, r, name, prov.Issuer, prov.SendsIss)
	if err == nil && p.user != ss.user {
		err = errors.New("started by another user")
	}
	if err != nil {
		http.Error(w, "connecting failed: "+err.Error(), http.StatusBadRequest)
		return
	}
	ctx := oidc.ClientContext(r.Context(), s.cfg.Client)
	tok, err := prov.oauth(s.callbackURL(name)).Exchange(ctx,
		r.URL.Query().Get("code"), oauth2.VerifierOption(p.verifier),
		oauth2.SetAuthURLParam("resource", prov.Resource))
	if err != nil || tok.RefreshToken == "" {
		http.Error(w, "connecting failed: no refresh token", http.StatusBadGateway)
		return
	}
	err = s.cfg.Vault.Put(ss.user, name, Token{Access: tok.AccessToken,
		Refresh: tok.RefreshToken, Expiry: s.expiry(tok)})
	if err != nil {
		http.Error(w, "connecting failed", http.StatusInternalServerError)
		return
	}
	fmt.Fprintf(w, "connected %s\n", name)
}

// end::connect[]

// expiry is when tok runs out by the service's clock. The token
// response says how long it lasts, not until when.
func (s *Service) expiry(tok *oauth2.Token) time.Time {
	return s.cfg.Now().Add(time.Duration(tok.ExpiresIn) * time.Second)
}

// tag::token-for[]

// TokenFor returns an access token for user's account at provider,
// refreshing it when it has run out. Calls for one user and provider
// share a refresh: with rotation, every refresh token works once, and
// two refreshes sent with the same one look to the provider like a
// stolen copy in use, so it revokes both.
func (s *Service) TokenFor(ctx context.Context, user, provider string) (string, error) {
	tok, err, _ := s.flight.Do(string(rowKey(user, provider)), func() (any, error) {
		return s.current(context.WithoutCancel(ctx), user, provider) // <1>
	})
	if err != nil {
		return "", err //nolint:wrapcheck // current's errors name the provider
	}
	return tok.(string), nil
}

// The margin before expiry at which a token counts as run out, so a
// request doesn't set off with a token that expires on the way.
const margin = 30 * time.Second

func (s *Service) current(ctx context.Context, user, name string) (string, error) {
	t, err := s.cfg.Vault.Get(user, name)
	if err != nil {
		return "", fmt.Errorf("%s: %w", name, err)
	}
	if s.cfg.Now().Before(t.Expiry.Add(-margin)) {
		return t.Access, nil
	}
	ctx, cancel := context.WithTimeout(oidc.ClientContext(ctx, s.cfg.Client),
		10*time.Second)
	defer cancel()
	prov := s.cfg.Providers[name]
	nt, err := prov.oauth("").TokenSource(ctx,
		&oauth2.Token{RefreshToken: t.Refresh}).Token() // <2>
	var re *oauth2.RetrieveError
	if errors.As(err, &re) && re.ErrorCode == "invalid_grant" {
		s.cfg.Vault.Delete(user, name) // <3>
		return "", fmt.Errorf("%s: %w: the connection was revoked", name, ErrNotConnected)
	}
	if err != nil {
		return "", fmt.Errorf("%s: refresh: %w", name, err)
	}
	next := Token{Access: nt.AccessToken, Refresh: nt.RefreshToken, Expiry: s.expiry(nt)}
	if next.Refresh == "" {
		next.Refresh = t.Refresh // the provider doesn't rotate
	}
	if err := s.cfg.Vault.Put(user, name, next); err != nil { // <4>
		return "", err
	}
	return next.Access, nil
}

// end::token-for[]

// tag::disconnect[]

// disconnect revokes the user's refresh token at the provider (RFC
// 7009), which also ends every token descended from it, and then
// forgets the credential. Deleting the row alone would leave a working
// refresh token in every backup of the table.
func (s *Service) disconnect(w http.ResponseWriter, r *http.Request, ss *session) {
	name, prov, ok := s.provider(r)
	if !ok {
		http.NotFound(w, r)
		return
	}
	t, err := s.cfg.Vault.Get(ss.user, name)
	if err != nil {
		http.Error(w, "not connected", http.StatusNotFound)
		return
	}
	if err := s.revoke(r.Context(), prov, t.Refresh); err != nil {
		http.Error(w, "the provider didn't confirm the revocation", http.StatusBadGateway)
		return
	}
	s.cfg.Vault.Delete(ss.user, name)
	w.WriteHeader(http.StatusNoContent)
}

// end::disconnect[]

func (s *Service) revoke(ctx context.Context, p Provider, refresh string) error {
	form := url.Values{"token": {refresh}, "token_type_hint": {"refresh_token"}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.RevokeURL,
		strings.NewReader(form.Encode()))
	if err != nil {
		return fmt.Errorf("revoke: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.SetBasicAuth(url.QueryEscape(p.ClientID), url.QueryEscape(p.ClientSecret))
	resp, err := s.cfg.Client.Do(req)
	if err != nil {
		return fmt.Errorf("revoke: %w", err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("revoke: %s", resp.Status)
	}
	return nil
}

// tag::ask[]

// ask runs one turn of the agent for the signed-in user. The model
// picks the tool and its arguments; the user it runs for comes from
// the session. Neither the model nor the browser ever sees a token.
func (s *Service) ask(w http.ResponseWriter, r *http.Request, ss *session) {
	var req struct {
		Question string `json:"question"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	if err := json.UnmarshalRead(r.Body, &req); err != nil {
		http.Error(w, "a JSON question is required", http.StatusBadRequest)
		return
	}
	name, args := s.cfg.Model(req.Question)
	tool, ok := s.cfg.Tools[name]
	reply := "I have no tool for that."
	if ok {
		out, err := tool(r.Context(), s, ss.user, args)
		switch {
		case errors.Is(err, ErrNotConnected):
			reply = fmt.Sprintf("I can't reach that account (%v). Connect it,"+
				" then ask again.", err)
		case err != nil:
			reply = "That didn't work: " + err.Error()
		default:
			reply = out
		}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.MarshalWrite(w, map[string]string{"reply": reply})
}

// end::ask[]
