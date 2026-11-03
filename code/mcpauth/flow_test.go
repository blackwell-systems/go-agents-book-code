package main

import (
	"bytes"
	"context"
	"flag"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/blackwell-systems/go-agents-book/code/mcpauth/authserver"
	rs "github.com/blackwell-systems/go-agents-book/code/mcpauth/resource"
	"github.com/blackwell-systems/go-agents-book/code/mcpauth/servers"
	"github.com/blackwell-systems/go-agents-book/code/tracker"
	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

var update = flag.Bool("update", false, "rewrite testdata/demo.txt")

// TestDemo runs the whole flow and compares what it prints with
// testdata/demo.txt. Run with -update after changing the flow.
func TestDemo(t *testing.T) {
	var out bytes.Buffer
	if err := run(t.Context(), &out); err != nil {
		t.Fatal(err)
	}
	golden := filepath.Join("testdata", "demo.txt")
	if *update {
		if err := os.WriteFile(golden, out.Bytes(), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(golden)
	if err != nil {
		t.Fatal(err)
	}
	if got := out.String(); got != string(want) {
		t.Errorf("output differs from %s:\n%s", golden, got)
	}
}

// A testWorld is an authorization server, a client's metadata
// document, and MCP servers to point the client at, in-process.
type testWorld struct {
	issuer, clientID, redirect string
	as                         *authserver.Server
	authorizes                 atomic.Int32 // requests to /authorize
	issues                     *tracker.Store
}

// newTestWorld starts an authorization server that issues tokens for
// the given resources, which the caller then serves.
func newTestWorld(t *testing.T, resources ...string) *testWorld {
	t.Helper()
	issues, err := tracker.Open(filepath.Join(t.TempDir(), "issues.json"), time.Now)
	if err != nil {
		t.Fatal(err)
	}
	w := &testWorld{issues: issues, redirect: "http://" + freeAddr(t) + "/callback"}
	site := httptest.NewUnstartedServer(nil)
	site.StartTLS()
	t.Cleanup(site.Close)
	w.clientID = site.URL + "/client.json"
	site.Config.Handler = ClientMetadata(w.clientID, "test", []string{w.redirect})

	asSrv := httptest.NewUnstartedServer(nil)
	w.issuer = "http://" + asSrv.Listener.Addr().String()
	rs := map[string][]string{}
	for _, r := range resources {
		rs[r] = []string{"issues:read", "issues:write"}
	}
	w.as, err = authserver.New(authserver.Config{Issuer: w.issuer, Resources: rs,
		MetadataClient: site.Client(), User: "reader"})
	if err != nil {
		t.Fatal(err)
	}
	asSrv.Config.Handler = http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/authorize" {
			w.authorizes.Add(1)
		}
		w.as.ServeHTTP(rw, r)
	})
	asSrv.Start()
	t.Cleanup(asSrv.Close)
	return w
}

// unstarted returns a server and the resource URL it will serve.
func unstarted(t *testing.T) (*httptest.Server, string) {
	s := httptest.NewUnstartedServer(nil)
	t.Cleanup(s.Close)
	return s, "http://" + s.Listener.Addr().String() + "/mcp"
}

func freeAddr(t *testing.T) string {
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().String()
}

// connect connects an SDK client to endpoint, authorizing through w's
// authorization server; tamper, if set, changes the authorization
// response before the SDK sees it.
func (w *testWorld) connect(t *testing.T, endpoint string,
	tamper func(*auth.AuthorizationResult)) (*mcp.ClientSession, error) {
	t.Helper()
	open := func(u string) error { return visit(t.Context(), http.DefaultClient, u) }
	fetch := LoopbackFetcher(w.redirect, open)
	if tamper != nil {
		inner := fetch
		fetch = func(ctx context.Context, a *auth.AuthorizationArgs) (*auth.AuthorizationResult, error) {
			r, err := inner(ctx, a)
			if err == nil {
				tamper(r)
			}
			return r, err
		}
	}
	h, err := NewOAuthHandler(w.clientID, w.redirect, fetch, nil)
	if err != nil {
		t.Fatal(err)
	}
	c := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil)
	s, err := c.Connect(t.Context(), &mcp.StreamableClientTransport{Endpoint: endpoint,
		OAuthHandler: h, DisableStandaloneSSE: true, MaxRetries: -1}, nil)
	if err != nil {
		return nil, fmt.Errorf("connect: %w", err)
	}
	t.Cleanup(func() { s.Close() })
	return s, nil
}

func (w *testWorld) serve(t *testing.T, s *httptest.Server, resource string) {
	h, err := trackerServer(resource, w.issuer, w.as.JWKSURL(), w.issues)
	if err != nil {
		t.Fatal(err)
	}
	s.Config.Handler = h
	s.Start()
}

func search(t *testing.T, s *mcp.ClientSession) error {
	_, err := s.CallTool(t.Context(), &mcp.CallToolParams{Name: "issue_search",
		Arguments: map[string]any{"phrase": "x"}})
	if err != nil {
		return fmt.Errorf("search: %w", err)
	}
	return nil
}

// tag::step-up-test[]

// TestStepUp checks the claim the guide makes about the SDK: its
// client steps up only on a 403 that says error="insufficient_scope",
// and its RequireBearerToken middleware doesn't say so. The server here
// starts by requiring issues:read for everything, and then, as after a
// deploy, issues:write too. With the SDK's middleware alone, the client
// gives up; with ToolScopes' challenge, it asks the user for the new
// scope and carries on.
func TestStepUp(t *testing.T) {
	for _, tc := range []struct {
		name           string
		challenge      bool // answer with ToolScopes' challenge
		wantAuthorizes int32
		wantErr        bool
	}{
		{"SDK middleware alone", false, 1, true},
		{"with the insufficient_scope challenge", true, 2, false},
		// end::step-up-test[]
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, resource := unstarted(t)
			w := newTestWorld(t, resource)
			v := &rs.Verifier{Issuer: w.issuer, Resource: resource, JWKSURL: w.as.JWKSURL()}
			meta := strings.Replace(resource, "/mcp", "/.well-known/oauth-protected-resource/mcp", 1)
			mcpH := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server {
				return servers.Tracker(w.issues)
			}, nil)
			require := func(scopes ...string) http.Handler {
				return auth.RequireBearerToken(v.Verify, &auth.RequireBearerTokenOptions{
					ResourceMetadataURL: meta, Scopes: scopes})(mcpH)
			}
			before := require("issues:read")
			after := require("issues:read", "issues:write")
			if tc.challenge {
				after = auth.RequireBearerToken(v.Verify, &auth.RequireBearerTokenOptions{
					ResourceMetadataURL: meta, Scopes: []string{"issues:read"}})(
					rs.ToolScopes(map[string][]string{"issue_search": {"issues:read", "issues:write"}},
						meta)(mcpH))
			}
			var upgraded atomic.Bool
			mux := http.NewServeMux()
			mux.Handle("GET /.well-known/oauth-protected-resource/mcp",
				auth.ProtectedResourceMetadataHandler(rs.Metadata(resource, w.issuer, []string{"issues:read"})))
			mux.Handle("/mcp", http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
				if upgraded.Load() {
					after.ServeHTTP(rw, r)
					return
				}
				before.ServeHTTP(rw, r)
			}))
			srv.Config.Handler = mux
			srv.Start()

			s, err := w.connect(t, resource, nil)
			if err != nil {
				t.Fatal(err)
			}
			if err := search(t, s); err != nil {
				t.Fatal(err)
			}
			upgraded.Store(true)
			err = search(t, s)
			if (err != nil) != tc.wantErr {
				t.Errorf("search after the upgrade: err = %v, want error %v", err, tc.wantErr)
			}
			if n := w.authorizes.Load(); n != tc.wantAuthorizes {
				t.Errorf("%d authorizations, want %d", n, tc.wantAuthorizes)
			}
		})
	}
}

// TestMixUp checks that a client refuses an authorization response
// whose iss isn't the authorization server it went to (RFC 9207): the
// code is never sent to a token endpoint.
func TestMixUp(t *testing.T) {
	srv, resource := unstarted(t)
	w := newTestWorld(t, resource)
	w.serve(t, srv, resource)
	_, err := w.connect(t, resource, func(r *auth.AuthorizationResult) {
		r.Iss = "https://evil.example.com"
	})
	if err == nil || !strings.Contains(err.Error(), "does not match expected issuer") {
		t.Errorf("err = %v, want an issuer mismatch", err)
	}
}

// TestImpersonatedMetadata checks that a client refuses protected
// resource metadata naming another resource than the one it called
// (RFC 9728, section 3.3): a server that points the client at its own
// metadata, claiming to be the victim, must not get the client to ask
// the victim's authorization server for a token.
func TestImpersonatedMetadata(t *testing.T) {
	srv, resource := unstarted(t)
	_, victim := unstarted(t)
	w := newTestWorld(t, victim)
	meta := strings.Replace(resource, "/mcp", "/.well-known/oauth-protected-resource/mcp", 1)
	var paths []string
	var mu sync.Mutex
	mux := http.NewServeMux()
	mux.Handle("GET /.well-known/oauth-protected-resource/mcp",
		auth.ProtectedResourceMetadataHandler(rs.Metadata(victim, w.issuer, []string{"issues:read"})))
	mux.Handle("/mcp", auth.RequireBearerToken(func(context.Context, string,
		*http.Request) (*auth.TokenInfo, error) {
		return nil, auth.ErrInvalidToken
	}, &auth.RequireBearerTokenOptions{ResourceMetadataURL: meta})(http.NotFoundHandler()))
	srv.Config.Handler = http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		mu.Lock()
		paths = append(paths, r.Method+" "+r.URL.Path)
		mu.Unlock()
		mux.ServeHTTP(rw, r)
	})
	srv.Start()
	if _, err := w.connect(t, resource, nil); err == nil {
		t.Error("connected through metadata for another resource")
	}
	if n := w.authorizes.Load(); n != 0 {
		t.Errorf("the victim's authorization server got %d authorization requests, want 0", n)
	}
	mu.Lock()
	t.Logf("requests to the impostor: %v", paths)
	mu.Unlock()
}
