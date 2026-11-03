package authserver

import (
	"crypto/rand"
	"crypto/subtle"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
)

// oidcScopes are the OpenID Connect scopes, which name no resource:
// openid asks for an ID token, email for the user's address in it, and
// offline_access for a refresh token.
var oidcScopes = []string{"email", "offline_access", "openid"}

// apiScopes drops the OpenID Connect scopes from scopes, leaving the
// ones a resource must define.
func apiScopes(scopes []string) []string {
	return slices.DeleteFunc(slices.Clone(scopes), func(s string) bool {
		return slices.Contains(oidcScopes, s)
	})
}

func (s *Server) signedIn(r *http.Request) string {
	if s.cfg.SignedIn != nil {
		return s.cfg.SignedIn(r)
	}
	return s.cfg.User
}

// authenticate identifies the client making a request to the token or
// revocation endpoint. A public client names itself in the form, or as
// the user in HTTP Basic authentication with an empty password (RFC
// 6749, section 2.3.1); golang.org/x/oauth2 tries both. A confidential
// client must also send its secret, either way.
func (s *Server) authenticate(w http.ResponseWriter, r *http.Request) (string, bool) {
	id, secret := r.PostForm.Get("client_id"), r.PostForm.Get("client_secret")
	if u, p, ok := r.BasicAuth(); ok {
		id, _ = url.QueryUnescape(u)
		secret, _ = url.QueryUnescape(p)
	}
	want, confidential := s.cfg.Secrets[id]
	if confidential && (secret == "" ||
		subtle.ConstantTimeCompare([]byte(secret), []byte(want)) != 1) {
		w.Header().Set("WWW-Authenticate", `Basic realm="token"`)
		writeJSON(w, http.StatusUnauthorized, map[string]string{
			"error": "invalid_client", "error_description": "client authentication failed"})
		return "", false
	}
	return id, true
}

// issue answers a token request for g: an access token, an ID token
// when g asked for openid, and a refresh token when it asked for
// offline_access. family is the refresh token family a refresh belongs
// to; "" means a new grant, which starts one.
func (s *Server) issue(w http.ResponseWriter, g grant, family string) {
	access, err := s.sign(g)
	if err != nil {
		tokenError(w, "server_error", "could not sign the token")
		return
	}
	resp := map[string]any{"access_token": access, "token_type": "Bearer",
		"expires_in": int(s.cfg.TokenTTL / time.Second),
		"scope":      strings.Join(g.scopes, " ")}
	if family == "" && slices.Contains(g.scopes, "openid") {
		id, err := s.signID(g)
		if err != nil {
			tokenError(w, "server_error", "could not sign the ID token")
			return
		}
		resp["id_token"] = id
	}
	if slices.Contains(g.scopes, "offline_access") {
		resp["refresh_token"] = s.newRefresh(g, family)
	}
	writeJSON(w, http.StatusOK, resp)
}

// signID issues an OpenID Connect ID token for g: for the client, not
// for any API, so its audience is the client's ID and its type is a
// plain JWT, which a resource server checking for at+jwt refuses.
func (s *Server) signID(g grant) (string, error) {
	s.mu.Lock()
	key, kid := s.key, s.kid
	s.mu.Unlock()
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.ES256,
		Key: jose.JSONWebKey{Key: key, KeyID: kid}},
		(&jose.SignerOptions{}).WithType("JWT"))
	if err != nil {
		return "", err //nolint:wrapcheck // the caller reports a server error
	}
	now := s.cfg.Now()
	claims := jwt.Claims{Issuer: s.cfg.Issuer, Subject: g.user,
		Audience: jwt.Audience{g.client}, IssuedAt: jwt.NewNumericDate(now),
		Expiry: jwt.NewNumericDate(now.Add(s.cfg.TokenTTL))}
	extra := struct {
		Nonce         string `json:"nonce,omitempty"`
		AuthTime      int64  `json:"auth_time"`
		Email         string `json:"email,omitempty"`
		EmailVerified bool   `json:"email_verified,omitempty"`
	}{Nonce: g.nonce, AuthTime: g.authTime.Unix()}
	if slices.Contains(g.scopes, "email") && strings.Contains(g.user, "@") {
		extra.Email, extra.EmailVerified = g.user, true
	}
	return jwt.Signed(signer).Claims(claims).Claims(extra).Serialize() //nolint:wrapcheck // as above
}

// A refreshToken is what a refresh token stands for: the grant it
// renews, the family of tokens descended from one authorization, and
// whether it has been used.
type refreshToken struct {
	g      grant
	family string
	used   bool
}

func (s *Server) newRefresh(g grant, family string) string {
	if family == "" {
		family = rand.Text()
	}
	tok := rand.Text()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.refresh[tok] = &refreshToken{g: g, family: family}
	return tok
}

// refreshGrant redeems a refresh token. Every refresh token works once:
// the response carries a new one (rotation), and presenting a used one
// again means two parties hold copies, so the server revokes the whole
// family, the thief's copy and the client's (RFC 9700, section 4.14.2).
func (s *Server) refreshGrant(w http.ResponseWriter, r *http.Request) {
	client, ok := s.authenticate(w, r)
	if !ok {
		return
	}
	f := r.PostForm
	s.mu.Lock()
	rt, found := s.refresh[f.Get("refresh_token")]
	why := ""
	switch {
	case !found || s.revoked[rt.family]:
		why = "unknown or revoked refresh token"
	case rt.g.client != client:
		why = "refresh token issued to another client"
	case rt.used:
		why = "refresh token already used: every token from this grant is revoked"
		s.revokeFamily(rt.family)
	default:
		rt.used = true
	}
	s.mu.Unlock()
	switch {
	case why != "":
		tokenError(w, "invalid_grant", why)
	case f.Get("resource") != "" && f.Get("resource") != rt.g.resource:
		tokenError(w, "invalid_target", "resource differs from the grant")
	default:
		s.issue(w, rt.g, rt.family)
	}
}

// revokeFamily revokes every refresh token in family. s.mu is held.
func (s *Server) revokeFamily(family string) {
	s.revoked[family] = true
	for tok, rt := range s.refresh {
		if rt.family == family {
			delete(s.refresh, tok)
		}
	}
}

// revoke is the revocation endpoint (RFC 7009). A client revokes a
// refresh token it holds, and with it the family. The answer is 200
// for a token the server doesn't know too, so the endpoint can't be
// used to test which tokens exist. Access tokens are JWTs and can't be
// revoked here; they expire.
func (s *Server) revoke(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	if err := r.ParseForm(); err != nil {
		tokenError(w, "invalid_request", "a form body is required")
		return
	}
	client, ok := s.authenticate(w, r)
	if !ok {
		return
	}
	s.mu.Lock()
	if rt, found := s.refresh[r.PostForm.Get("token")]; found && rt.g.client == client {
		s.revokeFamily(rt.family)
	}
	s.mu.Unlock()
	w.WriteHeader(http.StatusOK)
}

// userinfo answers with the claims of the user a sign-in's access
// token was issued for.
func (s *Server) userinfo(w http.ResponseWriter, r *http.Request) {
	scheme, tok, _ := strings.Cut(r.Header.Get("Authorization"), " ")
	sub, err := s.subject(tok, s.cfg.Issuer+"/userinfo")
	if !strings.EqualFold(scheme, "Bearer") || err != nil {
		w.Header().Set("WWW-Authenticate", `Bearer error="invalid_token"`)
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"sub": sub.user, "email": sub.user})
}
