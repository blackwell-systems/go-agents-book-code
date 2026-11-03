package authserver

import (
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
)

const webRedirect = "https://agent.example.com/callback"

// oidcSetup returns an authorization server with one confidential
// client, web, whose secret is s3cret.
func oidcSetup(t *testing.T) *httptest.Server {
	t.Helper()
	as, err := New(Config{Issuer: "https://idp.example.com",
		Resources: map[string][]string{resource: {"issues:read"}},
		Clients:   map[string][]string{"web": {webRedirect}},
		Secrets:   map[string]string{"web": "s3cret"}, User: "alice@example.com"})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(as)
	t.Cleanup(srv.Close)
	return srv
}

// codeFor runs an authorization request for web and returns the code.
func codeFor(t *testing.T, srv *httptest.Server, scope, res, nonce string) string {
	t.Helper()
	q := url.Values{"response_type": {"code"}, "client_id": {"web"},
		"redirect_uri": {webRedirect}, "state": {"s"}, "scope": {scope},
		"code_challenge": {challenge()}, "code_challenge_method": {"S256"}}
	if res != "" {
		q.Set("resource", res)
	}
	if nonce != "" {
		q.Set("nonce", nonce)
	}
	req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet,
		srv.URL+"/authorize?"+q.Encode(), nil)
	resp, err := noRedirect().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	loc, _ := url.Parse(resp.Header.Get("Location"))
	if loc.Query().Get("code") == "" {
		t.Fatalf("no code: %s", loc)
	}
	return loc.Query().Get("code")
}

// tokenReq posts form to the token endpoint as web with secret.
func tokenReq(t *testing.T, srv *httptest.Server, path, secret string,
	form url.Values) (int, map[string]any) {
	t.Helper()
	req, _ := http.NewRequestWithContext(t.Context(), http.MethodPost,
		srv.URL+path, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.SetBasicAuth("web", secret)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var body map[string]any
	_ = json.UnmarshalRead(resp.Body, &body)
	return resp.StatusCode, body
}

func redeem(t *testing.T, srv *httptest.Server, secret, code, res string) (int, map[string]any) {
	t.Helper()
	f := url.Values{"grant_type": {"authorization_code"}, "code": {code},
		"redirect_uri": {webRedirect}, "code_verifier": {verifier}}
	if res != "" {
		f.Set("resource", res)
	}
	return tokenReq(t, srv, "/token", secret, f)
}

// TestIDToken: a sign-in gets an ID token for the client, with the
// nonce it sent, typed so no resource server takes it for an access
// token; and the access token that comes with it is for userinfo only.
func TestIDToken(t *testing.T) {
	srv := oidcSetup(t)
	if status, body := redeem(t, srv, "",
		codeFor(t, srv, "openid email", "", "n-1"), ""); status != http.StatusUnauthorized {
		t.Errorf("a confidential client without its secret: %d %v", status, body)
	}
	status, body := redeem(t, srv, "s3cret", codeFor(t, srv, "openid email", "", "n-1"), "")
	raw, _ := body["id_token"].(string)
	if status != http.StatusOK || raw == "" {
		t.Fatalf("redeem: %d %v", status, body)
	}
	tok, err := jwt.ParseSigned(raw, []jose.SignatureAlgorithm{jose.ES256})
	if err != nil {
		t.Fatal(err)
	}
	var c jwt.Claims
	var ext struct {
		Nonce string `json:"nonce"`
		Email string `json:"email"`
	}
	if err := tok.UnsafeClaimsWithoutVerification(&c, &ext); err != nil {
		t.Fatal(err)
	}
	if typ := tok.Headers[0].ExtraHeaders[jose.HeaderType]; typ != "JWT" ||
		!slices.Equal(c.Audience, jwt.Audience{"web"}) || ext.Nonce != "n-1" ||
		ext.Email != "alice@example.com" {
		t.Errorf("ID token: typ %v, aud %v, nonce %q, email %q", typ, c.Audience,
			ext.Nonce, ext.Email)
	}
	req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL+"/userinfo", nil)
	req.Header.Set("Authorization", "Bearer "+body["access_token"].(string))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("userinfo with the sign-in's access token: %d", resp.StatusCode)
	}
}

// tag::rotation-test[]

// TestRefreshRotation: each refresh token works once, and using one a
// second time revokes every token descended from the same grant, the
// one the rightful client holds now included.
func TestRefreshRotation(t *testing.T) {
	srv := oidcSetup(t)
	_, body := redeem(t, srv, "s3cret",
		codeFor(t, srv, "issues:read offline_access", resource, ""), resource)
	first, _ := body["refresh_token"].(string)
	refresh := func(rt string) (int, map[string]any) {
		return tokenReq(t, srv, "/token", "s3cret", url.Values{
			"grant_type": {"refresh_token"}, "refresh_token": {rt}})
	}
	status, body := refresh(first)
	second, _ := body["refresh_token"].(string)
	if status != http.StatusOK || second == "" || second == first {
		t.Fatalf("first refresh: %d, rotated %v", status, second != first)
	}
	if status, body := refresh(first); status != http.StatusBadRequest ||
		body["error"] != "invalid_grant" {
		t.Errorf("the used token again: %d %v", status, body)
	}
	if status, _ := refresh(second); status != http.StatusBadRequest {
		t.Errorf("the newest token after the reuse: %d, want it revoked too", status)
	}
}

// end::rotation-test[]

// TestRevoke: revoking a refresh token ends it, and the endpoint says
// 200 to a token it doesn't know, so it reveals nothing.
func TestRevoke(t *testing.T) {
	srv := oidcSetup(t)
	_, body := redeem(t, srv, "s3cret",
		codeFor(t, srv, "issues:read offline_access", resource, ""), resource)
	rt, _ := body["refresh_token"].(string)
	for _, tok := range []string{rt, "made-up"} {
		if status, _ := tokenReq(t, srv, "/revoke", "s3cret",
			url.Values{"token": {tok}}); status != http.StatusOK {
			t.Errorf("revoke %s: %d", tok, status)
		}
	}
	if status, _ := tokenReq(t, srv, "/token", "s3cret", url.Values{
		"grant_type": {"refresh_token"}, "refresh_token": {rt}}); status != http.StatusBadRequest {
		t.Errorf("a revoked refresh token: %d, want 400", status)
	}
}
