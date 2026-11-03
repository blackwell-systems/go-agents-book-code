package agentweb

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/blackwell-systems/go-agents-book/code/mcpauth/authserver"
	"github.com/blackwell-systems/go-agents-book/code/mcpauth/resource"
	"github.com/blackwell-systems/go-agents-book/code/mcpauth/servers"
)

// A testWorld is an identity provider, a calendar with its own
// authorization server, and the agent service, in-process, on a clock
// the test can move.
type testWorld struct {
	svc                 *Service
	agent, idp, calAuth string
	tls                 *http.Transport
	refreshes           atomic.Int32 // refresh grants at the calendar
	mu                  sync.Mutex
	now                 time.Time
	modelArgs           []byte // what the stand-in model passes its tool
}

func (w *testWorld) clock() time.Time {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.now
}

func (w *testWorld) advance(d time.Duration) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.now = w.now.Add(d)
}

func newTestWorld(t *testing.T) *testWorld {
	t.Helper()
	w := &testWorld{now: time.Now().UTC()}
	agentSrv := httptest.NewUnstartedServer(nil)
	idpSrv, calAuthSrv, calSrv := httptest.NewUnstartedServer(nil),
		httptest.NewUnstartedServer(nil), httptest.NewUnstartedServer(nil)
	w.agent = "https://" + agentSrv.Listener.Addr().String()
	w.idp = "http://" + idpSrv.Listener.Addr().String()
	w.calAuth = "http://" + calAuthSrv.Listener.Addr().String()
	calendar := "http://" + calSrv.Listener.Addr().String()
	signedIn := func(r *http.Request) string {
		c, err := r.Cookie("signed-in-as")
		if err != nil {
			return ""
		}
		return c.Value
	}
	idp, err := authserver.New(authserver.Config{Issuer: w.idp,
		Clients:  map[string][]string{"agent-web": {w.agent + "/callback"}},
		Secrets:  map[string]string{"agent-web": "idp-secret"},
		SignedIn: signedIn, Now: w.clock})
	if err != nil {
		t.Fatal(err)
	}
	calAuth, err := authserver.New(authserver.Config{Issuer: w.calAuth,
		Resources: map[string][]string{calendar: {"calendar:read"}},
		Clients:   map[string][]string{"agent-web": {w.agent + "/connect/calendar/callback"}},
		Secrets:   map[string]string{"agent-web": "cal-secret"},
		SignedIn:  signedIn, Now: w.clock})
	if err != nil {
		t.Fatal(err)
	}
	idpSrv.Config.Handler = idp
	calAuthSrv.Config.Handler = http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/token" && r.ParseForm() == nil &&
			r.PostForm.Get("grant_type") == "refresh_token" {
			w.refreshes.Add(1)
		}
		calAuth.ServeHTTP(rw, r)
	})
	v := &resource.Verifier{Issuer: w.calAuth, Resource: calendar,
		JWKSURL: calAuth.JWKSURL(), Now: w.clock}
	calSrv.Config.Handler = servers.Calendar(v.Verify, "", map[string][]servers.Event{
		"alice@example.com": {{Start: w.now.Add(time.Hour), Title: "Design review"}}})
	for _, s := range []*httptest.Server{idpSrv, calAuthSrv, calSrv} {
		s.Start()
		t.Cleanup(s.Close)
	}
	agentSrv.StartTLS()
	t.Cleanup(agentSrv.Close)
	w.tls = agentSrv.Client().Transport.(*http.Transport)
	vault, err := NewVault(bytes.Repeat([]byte{1}, 32))
	if err != nil {
		t.Fatal(err)
	}
	w.svc, err = New(Config{BaseURL: w.agent, Issuer: w.idp,
		ClientID: "agent-web", ClientSecret: "idp-secret",
		Providers: map[string]Provider{"calendar": {Issuer: w.calAuth,
			AuthURL: w.calAuth + "/authorize", TokenURL: w.calAuth + "/token",
			RevokeURL: w.calAuth + "/revoke", ClientID: "agent-web",
			ClientSecret: "cal-secret", Resource: calendar,
			Scopes: []string{"calendar:read", "offline_access"}, SendsIss: true}},
		Vault: vault, Tools: map[string]Tool{"next_meeting": NextMeeting(calendar)},
		Model: func(string) (string, []byte) { return "next_meeting", w.modelArgs },
		Now:   w.clock})
	if err != nil {
		t.Fatal(err)
	}
	agentSrv.Config.Handler = w.svc
	return w
}

// browser is who's browser, signed in at both authorization servers.
func (w *testWorld) browser(who string) *http.Client {
	jar, _ := cookiejar.New(nil)
	for _, u := range []string{w.idp, w.calAuth} {
		p, _ := url.Parse(u)
		jar.SetCookies(p, []*http.Cookie{{Name: "signed-in-as", Value: who}})
	}
	return &http.Client{Jar: jar, Transport: w.tls}
}

// step sends GET u from b without following a redirect, and returns
// where it redirects to and the cookies it sets.
func step(t *testing.T, b *http.Client, u string) (string, []*http.Cookie) {
	t.Helper()
	c := *b
	c.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, u, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	return resp.Header.Get("Location"), resp.Cookies()
}

func do(t *testing.T, c *http.Client, method, u, origin, body string) (int, string) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), method, u, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if origin != "" {
		req.Header.Set("Origin", origin)
	}
	resp, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var b bytes.Buffer
	_, _ = b.ReadFrom(resp.Body)
	return resp.StatusCode, b.String()
}

func (w *testWorld) signIn(t *testing.T, b *http.Client) {
	t.Helper()
	if code, body := do(t, b, "GET", w.agent+"/", "", ""); code != http.StatusOK {
		t.Fatalf("sign in: %d %s", code, body)
	}
}

func (w *testWorld) connect(t *testing.T, b *http.Client) {
	t.Helper()
	if code, body := do(t, b, "POST", w.agent+"/connect/calendar", w.agent, ""); code != http.StatusOK {
		t.Fatalf("connect: %d %s", code, body)
	}
}

func (w *testWorld) ask(t *testing.T, b *http.Client) string {
	t.Helper()
	code, body := do(t, b, "POST", w.agent+"/ask", w.agent, `{"question":"next meeting?"}`)
	var r struct {
		Reply string `json:"reply"`
	}
	if code != http.StatusOK || json.Unmarshal([]byte(body), &r) != nil {
		t.Fatalf("ask: %d %s", code, body)
	}
	return r.Reply
}

// tag::signin-test[]

// TestSignInRefuses: an answer from the identity provider signs a
// browser in only if it belongs to the sign-in that browser started.
func TestSignInRefuses(t *testing.T) {
	w := newTestWorld(t)
	// start begins a sign-in in b and returns the URL the identity
	// provider would send the browser back to.
	start := func(b *http.Client, change func(url.Values)) *url.URL {
		loc, _ := step(t, b, w.agent+"/login")
		authz, _ := url.Parse(loc)
		q := authz.Query()
		if change != nil {
			change(q)
		}
		authz.RawQuery = q.Encode()
		loc, _ = step(t, b, authz.String())
		back, _ := url.Parse(loc)
		return back
	}
	with := func(u *url.URL, k, v string) string {
		q := u.Query()
		q.Set(k, v)
		c := *u
		c.RawQuery = q.Encode()
		return c.String()
	}
	victim, attacker := w.browser("alice@example.com"), w.browser("mallory@example.com")
	for _, c := range []struct {
		name string
		send func() (int, string)
	}{
		{"an answer this browser never asked for", func() (int, string) {
			back := start(attacker, nil)
			return do(t, w.browser("alice@example.com"), "GET", back.String(), "", "")
		}},
		{"a changed state", func() (int, string) {
			return do(t, victim, "GET", with(start(victim, nil), "state", "guess"), "", "")
		}},
		{"an answer with no iss, from a server that always sends one", func() (int, string) {
			back := start(victim, nil)
			q := back.Query()
			q.Del("iss")
			back.RawQuery = q.Encode()
			return do(t, victim, "GET", back.String(), "", "")
		}},
		{"an answer naming another issuer", func() (int, string) {
			return do(t, victim, "GET", with(start(victim, nil), "iss", "https://evil.example"), "", "")
		}},
		{"the attacker's code, with the victim's state", func() (int, string) {
			mine := start(attacker, nil)
			theirs := start(victim, nil)
			return do(t, victim, "GET", with(theirs, "code", mine.Query().Get("code")), "", "")
		}},
		{"a nonce changed on the way to the identity provider", func() (int, string) {
			back := start(victim, func(q url.Values) { q.Set("nonce", "attacker's") })
			return do(t, victim, "GET", back.String(), "", "")
		}},
	} {
		code, body := c.send()
		if code != http.StatusBadRequest || !strings.Contains(body, "sign-in failed") {
			t.Errorf("%s: %d %q, want a refusal", c.name, code, body)
		}
	}
}

// end::signin-test[]

// TestSessionCookie: the session cookie can't be read by scripts, sent
// over HTTP, sent by other sites, or set by a subdomain, and each
// sign-in gets a new one.
func TestSessionCookie(t *testing.T) {
	w := newTestWorld(t)
	b := w.browser("alice@example.com")
	var ids []string
	for range 2 {
		loc, _ := step(t, b, w.agent+"/login")
		loc, _ = step(t, b, loc)
		_, cookies := step(t, b, loc)
		for _, c := range cookies {
			if c.Name != sessionCookie || c.MaxAge < 0 {
				continue
			}
			if !c.Secure || !c.HttpOnly || c.SameSite != http.SameSiteStrictMode ||
				c.Path != "/" || c.Domain != "" {
				t.Errorf("session cookie %+v", c)
			}
			ids = append(ids, c.Value)
		}
	}
	if len(ids) != 2 || ids[0] == ids[1] {
		t.Errorf("session IDs over two sign-ins: %q", ids)
	}
}

// TestCrossSiteRefused: a POST from another site, or with no Origin,
// changes nothing, even with the session cookie.
func TestCrossSiteRefused(t *testing.T) {
	w := newTestWorld(t)
	b := w.browser("alice@example.com")
	w.signIn(t, b)
	for _, origin := range []string{"https://evil.example", ""} {
		if code, _ := do(t, b, "POST", w.agent+"/ask", origin,
			`{"question":"x"}`); code != http.StatusForbidden {
			t.Errorf("POST /ask with Origin %q: %d, want 403", origin, code)
		}
	}
}

// tag::vault-test[]

// TestVault: a row opens only as the user and provider it was stored
// for, unchanged, with the key it was sealed with.
func TestVault(t *testing.T) {
	key := bytes.Repeat([]byte{1}, 32)
	v, err := NewVault(key)
	if err != nil {
		t.Fatal(err)
	}
	if err := v.Put("alice", "calendar", Token{Access: "a", Refresh: "r"}); err != nil {
		t.Fatal(err)
	}
	if got, err := v.Get("alice", "calendar"); err != nil || got.Refresh != "r" {
		t.Fatalf("Get = %+v, %v", got, err)
	}
	alices := v.rows[string(rowKey("alice", "calendar"))]
	other, _ := NewVault(bytes.Repeat([]byte{2}, 32))
	for _, c := range []struct {
		name  string
		v     *Vault
		user  string
		setup func()
	}{
		{"copied to bob's row", v, "bob", func() {
			v.rows[string(rowKey("bob", "calendar"))] = alices
		}},
		{"one byte changed", v, "alice", func() {
			bad := bytes.Clone(alices)
			bad[len(bad)-1] ^= 1
			v.rows[string(rowKey("alice", "calendar"))] = bad
		}},
		{"opened with another key", other, "alice", func() {
			other.rows[string(rowKey("alice", "calendar"))] = alices
		}},
	} {
		c.setup()
		if _, err := c.v.Get(c.user, "calendar"); err == nil ||
			!strings.Contains(err.Error(), "doesn't open") {
			t.Errorf("%s: Get = %v, want it refused", c.name, err)
		}
	}
}

// end::vault-test[]

// tag::refresh-test[]

// TestOneRefreshAtATime: many tool calls finding the token expired at
// once share one refresh. Each sending its own would reuse the refresh
// token, and the provider would revoke the connection.
func TestOneRefreshAtATime(t *testing.T) {
	w := newTestWorld(t)
	b := w.browser("alice@example.com")
	w.signIn(t, b)
	w.connect(t, b)
	w.advance(10 * time.Minute)
	var wg sync.WaitGroup
	toks := make([]string, 20)
	errs := make([]error, 20)
	for i := range toks {
		wg.Go(func() {
			toks[i], errs[i] = w.svc.TokenFor(t.Context(), "alice@example.com", "calendar")
		})
	}
	wg.Wait()
	for i := range toks {
		if errs[i] != nil || toks[i] != toks[0] {
			t.Fatalf("call %d: %v, or a different token", i, errs[i])
		}
	}
	if n := w.refreshes.Load(); n != 1 {
		t.Errorf("%d refreshes, want 1", n)
	}
	if reply := w.ask(t, b); !strings.Contains(reply, "Design review") {
		t.Errorf("after the refresh: %q", reply)
	}
}

// end::refresh-test[]

// TestRefreshSurvivesCancel: a caller that gives up mid-refresh doesn't
// lose the rotated token. The refresh finishes and is stored; were it
// dropped, the next refresh would reuse the old token and lose the
// connection.
func TestRefreshSurvivesCancel(t *testing.T) {
	w := newTestWorld(t)
	b := w.browser("alice@example.com")
	w.signIn(t, b)
	w.connect(t, b)
	w.advance(10 * time.Minute)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := w.svc.TokenFor(ctx, "alice@example.com", "calendar"); err != nil {
		t.Fatalf("refresh with a cancelled context: %v", err)
	}
	w.advance(10 * time.Minute)
	if _, err := w.svc.TokenFor(t.Context(), "alice@example.com", "calendar"); err != nil {
		t.Errorf("the next refresh: %v", err)
	}
}

// TestDisconnectRevokes: disconnecting revokes the refresh token at the
// provider before forgetting it, so a copy left in a backup is dead.
func TestDisconnectRevokes(t *testing.T) {
	w := newTestWorld(t)
	b := w.browser("alice@example.com")
	w.signIn(t, b)
	w.connect(t, b)
	saved, err := w.svc.cfg.Vault.Get("alice@example.com", "calendar")
	if err != nil {
		t.Fatal(err)
	}
	if code, body := do(t, b, "POST", w.agent+"/connect/calendar/disconnect",
		w.agent, ""); code != http.StatusNoContent {
		t.Fatalf("disconnect: %d %s", code, body)
	}
	if _, err := w.svc.cfg.Vault.Get("alice@example.com", "calendar"); err == nil {
		t.Error("the credential is still stored")
	}
	form := url.Values{"grant_type": {"refresh_token"}, "refresh_token": {saved.Refresh}}
	req, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, w.calAuth+"/token",
		strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.SetBasicAuth("agent-web", "cal-secret")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("the backed-up refresh token after disconnecting: %d, want 400", resp.StatusCode)
	}
}

// TestToolRunsAsSessionUser: a tool runs as the signed-in user, whatever
// the model puts in its arguments.
func TestToolRunsAsSessionUser(t *testing.T) {
	w := newTestWorld(t)
	alice, bob := w.browser("alice@example.com"), w.browser("bob@example.com")
	w.signIn(t, alice)
	w.connect(t, alice)
	w.signIn(t, bob)
	w.modelArgs = []byte(`{"user":"alice@example.com"}`)
	if reply := w.ask(t, bob); !strings.Contains(reply, "not connected") {
		t.Errorf("bob, with the model naming alice: %q", reply)
	}
}
