// Command agentweb runs an agent service that people use from a
// browser, on one machine, with no API key and no network: an identity
// provider, a calendar service with its own authorization server, the
// agent service, and stand-ins for two people's browsers. It prints
// every request, never a token, while alice signs in, connects her
// calendar, and asks about her meetings, including after her token
// expires and after a copy of her refresh token is stolen.
package main

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"fmt"
	"io"
	"log"
	"maps"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/blackwell-systems/go-agents-book/code/mcpauth/agentweb"
	"github.com/blackwell-systems/go-agents-book/code/mcpauth/authserver"
	"github.com/blackwell-systems/go-agents-book/code/mcpauth/resource"
	"github.com/blackwell-systems/go-agents-book/code/mcpauth/servers"
)

func main() {
	if err := run(os.Stdout); err != nil {
		log.Fatal(err)
	}
}

// tag::run[]

func run(out io.Writer) error {
	w, err := newWorld(out)
	if err != nil {
		return err
	}
	defer w.stop()
	alice, bob := w.browser("alice"), w.browser("bob")

	fmt.Fprintln(out, "1. Alice opens the agent service and signs in")
	if err := w.signIn(alice); err != nil {
		return err
	}
	fmt.Fprintln(out, "\n2. She asks for her next meeting")
	w.ask(alice, "What's my next meeting?")
	fmt.Fprintln(out, "\n3. She connects her calendar")
	w.post(alice, "/connect/calendar")
	stolen, _ := w.vault.Get("alice@example.com", "calendar") // for step 7
	fmt.Fprintln(out, "\n4. She asks again")
	w.ask(alice, "What's my next meeting?")
	fmt.Fprintln(out, "\n5. Ten minutes later, her token has expired; two questions at once")
	w.clock.advance(10 * time.Minute)
	w.together(func() { w.ask(alice, "Any meeting soon?") },
		func() { w.ask(alice, "When's my next meeting?") })
	fmt.Fprintln(out, "\n6. Bob signs in and asks")
	if err := w.signIn(bob); err != nil {
		return err
	}
	w.ask(bob, "What's my next meeting?")
	fmt.Fprintln(out, "\n7. A copy of alice's first refresh token is stolen")
	w.steal(stolen.Refresh, "")
	w.steal(stolen.Refresh, w.calSecret)
	w.clock.advance(10 * time.Minute)
	w.ask(alice, "What's my next meeting?")
	fmt.Fprintln(out, "\n8. Alice signs out")
	return w.signOut(alice)
}

// end::run[]

// A world is the servers, a shared clock, and the log.
type world struct {
	out                           io.Writer
	clock                         *clock
	agent, idp, calAuth, calendar string // URLs
	roles                         map[string]string
	vault                         *agentweb.Vault
	agentTLS                      *http.Transport // trusts the agent's test certificate
	calSecret                     string
	stop                          func()
	logMu                         sync.Mutex
	collect                       bool // gather lines to print sorted, for concurrent steps
	collected                     []string
}

const idpSecret, calSecret = "agent-web-secret", "agent-web-calendar-secret"

func newWorld(out io.Writer) (*world, error) {
	// The clock starts at the real time: the MCP SDK's middleware checks
	// a token's expiry against time.Now, whatever the verifier's clock.
	w := &world{out: out, clock: &clock{t: time.Now().UTC().Truncate(time.Second)},
		calSecret: calSecret}
	fmt.Fprintln(out, "In the log: agent is the agent service, idp the identity provider"+
		"\nusers sign in with, cal-auth the calendar's authorization server,"+
		"\nand calendar its API. Lines starting \"agent ->\" are requests the"+
		"\nagent service makes; the rest are the browsers'.")
	fmt.Fprintln(out)
	agentSrv := httptest.NewUnstartedServer(nil)
	idpSrv, calAuthSrv, calSrv := httptest.NewUnstartedServer(nil),
		httptest.NewUnstartedServer(nil), httptest.NewUnstartedServer(nil)
	w.agent = "https://" + agentSrv.Listener.Addr().String()
	w.idp = "http://" + idpSrv.Listener.Addr().String()
	w.calAuth = "http://" + calAuthSrv.Listener.Addr().String()
	w.calendar = "http://" + calSrv.Listener.Addr().String()
	w.roles = map[string]string{host(w.agent): "agent", host(w.idp): "idp",
		host(w.calAuth): "cal-auth", host(w.calendar): "calendar"}
	signedIn := func(r *http.Request) string { // the person at the browser
		c, err := r.Cookie("signed-in-as")
		if err != nil {
			return ""
		}
		return c.Value
	}
	idp, err := authserver.New(authserver.Config{Issuer: w.idp,
		Clients:  map[string][]string{"agent-web": {w.agent + "/callback"}},
		Secrets:  map[string]string{"agent-web": idpSecret},
		SignedIn: signedIn, Now: w.clock.now})
	if err != nil {
		return nil, fmt.Errorf("world: %w", err)
	}
	calAuth, err := authserver.New(authserver.Config{Issuer: w.calAuth,
		Resources: map[string][]string{w.calendar: {"calendar:read"}},
		Clients: map[string][]string{"agent-web": {
			w.agent + "/connect/calendar/callback"}},
		Secrets:  map[string]string{"agent-web": calSecret},
		SignedIn: signedIn, Now: w.clock.now})
	if err != nil {
		return nil, fmt.Errorf("world: %w", err)
	}
	v := &resource.Verifier{Issuer: w.calAuth, Resource: w.calendar,
		JWKSURL: calAuth.JWKSURL(), Now: w.clock.now}
	day := time.Date(2026, 11, 3, 0, 0, 0, 0, time.UTC)
	calSrv.Config.Handler = servers.Calendar(v.Verify, "", map[string][]servers.Event{
		"alice@example.com": {{Start: day.Add(14 * time.Hour), Title: "Design review"}},
		"bob@example.com":   {{Start: day.Add(16 * time.Hour), Title: "Budget"}}})
	idpSrv.Config.Handler, calAuthSrv.Config.Handler = idp, calAuth
	for _, s := range []*httptest.Server{idpSrv, calAuthSrv, calSrv} {
		s.Start()
	}
	agentSrv.StartTLS()
	w.agentTLS = agentSrv.Client().Transport.(*http.Transport)
	w.stop = func() {
		for _, s := range []*httptest.Server{agentSrv, idpSrv, calAuthSrv, calSrv} {
			s.Close()
		}
	}
	w.vault, err = agentweb.NewVault(bytes.Repeat([]byte{7}, 32)) // from a KMS, in production
	if err != nil {
		w.stop()
		return nil, err //nolint:wrapcheck // NewVault's errors say what's wrong
	}
	fmt.Fprintln(out, "0. The agent service starts and reads the identity provider's metadata")
	svc, err := agentweb.New(agentweb.Config{BaseURL: w.agent, Issuer: w.idp,
		ClientID: "agent-web", ClientSecret: idpSecret,
		Providers: map[string]agentweb.Provider{"calendar": {Issuer: w.calAuth,
			AuthURL: w.calAuth + "/authorize", TokenURL: w.calAuth + "/token",
			RevokeURL: w.calAuth + "/revoke", ClientID: "agent-web",
			ClientSecret: calSecret, Resource: w.calendar,
			Scopes: []string{"calendar:read", "offline_access"}, SendsIss: true}},
		Vault: w.vault,
		Tools: map[string]agentweb.Tool{"next_meeting": agentweb.NextMeeting(w.calendar)},
		Model: func(q string) (string, []byte) {
			if strings.Contains(strings.ToLower(q), "meeting") {
				return "next_meeting", nil
			}
			return "", nil
		},
		Client: &http.Client{Transport: logger{w, "agent ->", http.DefaultTransport}},
		Now:    w.clock.now})
	if err != nil {
		w.stop()
		return nil, err //nolint:wrapcheck // New's errors name the service
	}
	agentSrv.Config.Handler = svc
	fmt.Fprintln(out)
	return w, nil
}

// browser is a person's browser: a cookie jar, already signed in at the
// identity provider and the calendar's authorization server as who.
func (w *world) browser(who string) *http.Client {
	jar, _ := cookiejar.New(nil)
	for _, u := range []string{w.idp, w.calAuth} {
		p, _ := url.Parse(u)
		jar.SetCookies(p, []*http.Cookie{{Name: "signed-in-as",
			Value: who + "@example.com"}})
	}
	return &http.Client{Jar: jar, Transport: logger{w, who, w.agentTLS}}
}

func (w *world) signIn(b *http.Client) error {
	if _, err := w.get(b, "/"); err != nil {
		return err
	}
	page, err := w.get(b, "/") // the callback page's refresh
	if err != nil {
		return err
	}
	fmt.Fprintf(w.out, "   page: %s", page)
	return nil
}

func (w *world) get(b *http.Client, path string) (string, error) {
	req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet,
		w.agent+path, nil)
	resp, err := b.Do(req)
	if err != nil {
		return "", fmt.Errorf("get %s: %w", path, err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return string(body), nil
}

func (w *world) post(b *http.Client, path string) string {
	req, _ := http.NewRequestWithContext(context.Background(), http.MethodPost,
		w.agent+path, nil)
	req.Header.Set("Origin", w.agent)
	resp, err := b.Do(req)
	if err != nil {
		return err.Error()
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if len(body) > 0 {
		fmt.Fprintf(w.out, "   page: %s", body)
	}
	return string(body)
}

// ask sends a question to the agent and prints the reply.
func (w *world) ask(b *http.Client, q string) {
	body, _ := json.Marshal(map[string]string{"question": q})
	req, _ := http.NewRequestWithContext(context.Background(), http.MethodPost,
		w.agent+"/ask", bytes.NewReader(body))
	req.Header.Set("Origin", w.agent)
	req.Header.Set("Content-Type", "application/json")
	resp, err := b.Do(req)
	if err != nil {
		w.print("   error: " + err.Error())
		return
	}
	defer resp.Body.Close()
	var r struct {
		Reply string `json:"reply"`
	}
	_ = json.UnmarshalRead(resp.Body, &r)
	w.print("   reply: " + r.Reply)
}

// together runs fs at once, and prints what they logged sorted, with
// repeats counted, since their order is up to the scheduler.
func (w *world) together(fs ...func()) {
	w.logMu.Lock()
	w.collect = true
	w.logMu.Unlock()
	var wg sync.WaitGroup
	for _, f := range fs {
		wg.Go(f)
	}
	wg.Wait()
	w.logMu.Lock()
	counts := map[string]int{}
	for _, l := range w.collected {
		counts[l]++
	}
	w.collect, w.collected = false, nil
	w.logMu.Unlock()
	w.print("   (these ran at the same time, so their lines are sorted)")
	for _, l := range slices.Sorted(maps.Keys(counts)) {
		if counts[l] > 1 {
			l += fmt.Sprintf("  (x%d)", counts[l])
		}
		w.print(l)
	}
}

// steal redeems a stolen refresh token at the calendar's authorization
// server, with the service's client secret or without.
func (w *world) steal(refresh, secret string) {
	form := url.Values{"grant_type": {"refresh_token"}, "refresh_token": {refresh}}
	req, _ := http.NewRequestWithContext(context.Background(), http.MethodPost,
		w.calAuth+"/token", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.SetBasicAuth("agent-web", secret)
	who := "thief"
	if secret != "" {
		who = "thief+secret"
	}
	resp, err := (&http.Client{Transport: logger{w, who, http.DefaultTransport}}).Do(req)
	if err == nil {
		resp.Body.Close()
	}
}

// signOut signs out, then sends the old session cookie again.
func (w *world) signOut(b *http.Client) error {
	u, _ := url.Parse(w.agent)
	var old *http.Cookie
	for _, c := range b.Jar.Cookies(u) {
		if c.Name == "__Host-Http-session" {
			old = c
		}
	}
	w.post(b, "/logout")
	req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet,
		w.agent+"/", nil)
	req.AddCookie(old)
	c := &http.Client{Transport: logger{w, "copy", w.agentTLS},
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}}
	resp, err := c.Do(req)
	if err != nil {
		return fmt.Errorf("sign out: %w", err)
	}
	resp.Body.Close()
	return nil
}

func (w *world) print(line string) {
	w.logMu.Lock()
	defer w.logMu.Unlock()
	if w.collect {
		w.collected = append(w.collected, line)
		return
	}
	fmt.Fprintln(w.out, line)
}

func host(u string) string {
	p, _ := url.Parse(u)
	return p.Host
}

// A clock is the time every server in the world agrees on.
type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *clock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

// logger prints each request: who sent it, to which server, what it
// was for, and the answer. It never prints a token.
type logger struct {
	w    *world
	who  string
	base http.RoundTripper
}

func (l logger) RoundTrip(req *http.Request) (*http.Response, error) {
	what := l.describe(req)
	resp, err := l.base.RoundTrip(req)
	if err != nil {
		return nil, err //nolint:wrapcheck // a transport passes errors through
	}
	answer := fmt.Sprint(resp.StatusCode)
	if loc := resp.Header.Get("Location"); loc != "" {
		answer += " to " + l.name(loc)
	}
	if resp.StatusCode >= 400 {
		answer += " " + l.oauthError(resp)
	}
	l.w.print(strings.TrimRight(fmt.Sprintf("   %-12s %-4s %-8s %s%s", l.who, req.Method,
		l.w.roles[req.URL.Host], req.URL.Path, what), " ") + "  -> " + answer)
	return resp, nil
}

// describe says what a request carries, by name only.
func (l logger) describe(req *http.Request) string {
	q := req.URL.Query()
	switch {
	case req.URL.Path == "/authorize":
		scopes := strings.Fields(q.Get("scope"))
		slices.Sort(scopes)
		s := fmt.Sprintf("  scope=%q", strings.Join(scopes, " "))
		if r := q.Get("resource"); r != "" {
			s += " resource=" + l.name(r)
		}
		s += " " + q.Get("code_challenge_method") + ", state"
		if q.Get("nonce") != "" {
			s += ", nonce"
		}
		return s
	case strings.HasSuffix(req.URL.Path, "/callback"):
		return "  code, state, iss=" + l.name(q.Get("iss"))
	case req.URL.Path == "/token" && req.Body != nil:
		b, _ := io.ReadAll(req.Body)
		req.Body = io.NopCloser(bytes.NewReader(b))
		f, _ := url.ParseQuery(string(b))
		return "  " + f.Get("grant_type")
	}
	return ""
}

// oauthError reads the error code from an OAuth error response, and
// puts the body back.
func (l logger) oauthError(resp *http.Response) string {
	b, _ := io.ReadAll(resp.Body)
	resp.Body = io.NopCloser(bytes.NewReader(b))
	var e struct {
		Error string `json:"error"`
		Desc  string `json:"error_description"`
	}
	if json.Unmarshal(b, &e) != nil || e.Error == "" {
		return strings.TrimSpace(string(b))
	}
	return e.Error + ": " + e.Desc
}

// name replaces the scheme and address in u with the server's role.
func (l logger) name(u string) string {
	p, err := url.Parse(u)
	if err != nil || p.Host == "" {
		return u
	}
	return l.w.roles[p.Host] + p.Path
}
