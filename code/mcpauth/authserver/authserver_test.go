package authserver

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

const resource = "https://mcp.example.com/mcp"

// setup returns an authorization server whose clients are a
// pre-registered one and a metadata document whose client_id is right
// (/good.json) or names another URL (/liar.json).
func setup(t *testing.T) (*httptest.Server, *Server, string) {
	site := httptest.NewTLSServer(nil)
	t.Cleanup(site.Close)
	site.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := site.URL + r.URL.Path
		if r.URL.Path == "/liar.json" {
			id = site.URL + "/someone-else.json"
		}
		_ = json.MarshalWrite(w, map[string]any{"client_id": id,
			"client_name": "x", "redirect_uris": []string{"http://127.0.0.1:9/cb"}})
	})
	as, err := New(Config{Issuer: "https://auth.example.com",
		Resources:      map[string][]string{resource: {"issues:read"}},
		Clients:        map[string][]string{"pre": {"http://127.0.0.1:9/cb"}},
		MetadataClient: site.Client(), User: "u"})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(as)
	t.Cleanup(srv.Close)
	return srv, as, site.URL
}

func noRedirect() *http.Client {
	return &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
}

const verifier = "a-verifier-long-enough-to-satisfy-rfc-7636-rules-0123"

func challenge() string {
	s := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(s[:])
}

// authorize sends an authorization request and returns the status and
// where the server redirected to, if it did.
func authorize(t *testing.T, srv *httptest.Server, change func(url.Values)) (int, *url.URL) {
	q := url.Values{"response_type": {"code"}, "client_id": {"pre"},
		"redirect_uri": {"http://127.0.0.1:9/cb"}, "state": {"s"},
		"code_challenge": {challenge()}, "code_challenge_method": {"S256"},
		"resource": {resource}, "scope": {"issues:read"}}
	if change != nil {
		change(q)
	}
	req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet,
		srv.URL+"/authorize?"+q.Encode(), nil)
	resp, err := noRedirect().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	loc, _ := url.Parse(resp.Header.Get("Location"))
	return resp.StatusCode, loc
}

// TestAuthorize checks what the authorization endpoint refuses, and
// that it never redirects to a URI it hasn't matched to the client.
func TestAuthorize(t *testing.T) {
	srv, _, site := setup(t)
	for _, tc := range []struct {
		name   string
		change func(url.Values)
		status int    // 302 means redirected back to the client
		err    string // the error in the redirect, if any
	}{
		{"good", nil, http.StatusFound, ""},
		{"unregistered redirect", func(q url.Values) {
			q.Set("redirect_uri", "https://evil.example.com/cb")
		}, http.StatusBadRequest, ""},
		{"metadata document", func(q url.Values) {
			q.Set("client_id", site+"/good.json")
		}, http.StatusFound, ""},
		{"metadata that names another URL", func(q url.Values) {
			q.Set("client_id", site+"/liar.json")
		}, http.StatusBadRequest, ""},
		{"no PKCE", func(q url.Values) { q.Del("code_challenge") },
			http.StatusFound, "invalid_request"},
		{"plain PKCE", func(q url.Values) { q.Set("code_challenge_method", "plain") },
			http.StatusFound, "invalid_request"},
		{"no resource", func(q url.Values) { q.Del("resource") },
			http.StatusFound, "invalid_target"},
		{"unknown scope", func(q url.Values) { q.Set("scope", "issues:admin") },
			http.StatusFound, "invalid_scope"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			status, loc := authorize(t, srv, tc.change)
			if status != tc.status {
				t.Fatalf("status %d, want %d", status, tc.status)
			}
			if tc.status != http.StatusFound {
				return
			}
			if !strings.HasPrefix(loc.String(), "http://127.0.0.1:9/cb") {
				t.Errorf("redirected to %s", loc)
			}
			q := loc.Query()
			if q.Get("error") != tc.err || q.Get("iss") != "https://auth.example.com" {
				t.Errorf("redirect %v, want error %q and iss", q, tc.err)
			}
		})
	}
}

// TestToken checks the token endpoint: the PKCE verifier must match,
// a code works once, and the resource must be the one authorized.
func TestToken(t *testing.T) {
	srv, _, _ := setup(t)
	code := func() string {
		_, loc := authorize(t, srv, nil)
		return loc.Query().Get("code")
	}
	redeem := func(c string, change func(url.Values)) (int, string) {
		f := url.Values{"grant_type": {"authorization_code"}, "code": {c},
			"client_id": {"pre"}, "redirect_uri": {"http://127.0.0.1:9/cb"},
			"code_verifier": {verifier}, "resource": {resource}}
		if change != nil {
			change(f)
		}
		req, _ := http.NewRequestWithContext(t.Context(), http.MethodPost,
			srv.URL+"/token", strings.NewReader(f.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var body struct {
			Error string `json:"error"`
		}
		_ = json.UnmarshalRead(resp.Body, &body)
		return resp.StatusCode, body.Error
	}
	c := code()
	if st, e := redeem(c, nil); st != http.StatusOK {
		t.Fatalf("good code: %d %s", st, e)
	}
	if _, e := redeem(c, nil); e != "invalid_grant" {
		t.Errorf("code reused: error %q, want invalid_grant", e)
	}
	if _, e := redeem(code(), func(f url.Values) {
		f.Set("code_verifier", strings.Repeat("x", 50))
	}); e != "invalid_grant" {
		t.Errorf("wrong verifier: error %q, want invalid_grant", e)
	}
	if _, e := redeem(code(), func(f url.Values) {
		f.Set("resource", "https://other.example.com/mcp")
	}); e != "invalid_target" {
		t.Errorf("another resource: error %q, want invalid_target", e)
	}
}
