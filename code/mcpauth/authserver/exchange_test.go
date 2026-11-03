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

const (
	gw      = "https://gateway.example.com/mcp"
	refunds = "https://refunds.example.com/mcp"
)

// TestExchange: the gateway trades a token issued for it for one issued
// for an upstream, for the same user, with itself and the agent as the
// actors; and nothing else gets a token out of the endpoint.
func TestExchange(t *testing.T) {
	as, err := New(Config{Issuer: "https://auth.example.com",
		Resources: map[string][]string{gw: {"gateway:tools"},
			refunds: {"refunds:read"}, resource: {"issues:read"}},
		Exchangers: map[string]Exchanger{"gateway": {Secret: "s3cret",
			From: gw, To: []string{refunds}}}})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(as)
	t.Cleanup(srv.Close)
	agentTok, err := as.Mint("alice", "billing-agent", gw, []string{"gateway:tools"})
	if err != nil {
		t.Fatal(err)
	}
	elsewhere, err := as.Mint("alice", "billing-agent", resource, []string{"issues:read"})
	if err != nil {
		t.Fatal(err)
	}
	exchange := func(secret, subject, target string) (int, map[string]any) {
		f := url.Values{"grant_type": {tokenExchange}, "subject_token": {subject},
			"subject_token_type": {accessTokenType}, "resource": {target},
			"scope": {"refunds:read"}}
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost,
			srv.URL+"/token", strings.NewReader(f.Encode()))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.SetBasicAuth("gateway", secret)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var body map[string]any
		if err := json.UnmarshalRead(resp.Body, &body); err != nil {
			t.Fatal(err)
		}
		return resp.StatusCode, body
	}
	for _, c := range []struct {
		name, secret, subject, target, want string
	}{
		{"wrong secret", "guess", agentTok, refunds, "invalid_client"},
		{"a resource it may not reach", "s3cret", agentTok, resource, "invalid_target"},
		{"a token issued for another server", "s3cret", elsewhere, refunds, "invalid_grant"},
		{"not a token", "s3cret", "x.y.z", refunds, "invalid_grant"},
	} {
		if _, body := exchange(c.secret, c.subject, c.target); body["error"] != c.want {
			t.Errorf("%s: %v, want %s", c.name, body, c.want)
		}
	}
	status, body := exchange("s3cret", agentTok, refunds)
	tok, _ := body["access_token"].(string)
	if status != http.StatusOK || tok == "" {
		t.Fatalf("exchange: %d %v", status, body)
	}
	parsed, err := jwt.ParseSigned(tok, []jose.SignatureAlgorithm{jose.ES256})
	if err != nil {
		t.Fatal(err)
	}
	var c jwt.Claims
	var ext struct {
		ClientID string `json:"client_id"`
		Act      *actor `json:"act"`
	}
	if err := parsed.UnsafeClaimsWithoutVerification(&c, &ext); err != nil {
		t.Fatal(err)
	}
	var actors []string
	for a := ext.Act; a != nil; a = a.Act {
		actors = append(actors, a.Sub)
	}
	if c.Subject != "alice" || !slices.Equal(c.Audience, jwt.Audience{refunds}) ||
		!slices.Equal(actors, []string{"gateway", "billing-agent"}) {
		t.Errorf("exchanged token: sub %s, aud %v, actors %v", c.Subject,
			c.Audience, actors)
	}
}
