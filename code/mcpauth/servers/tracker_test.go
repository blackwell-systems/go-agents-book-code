package servers_test

import (
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/blackwell-systems/go-agents-book/code/mcpauth/authserver"
	"github.com/blackwell-systems/go-agents-book/code/mcpauth/resource"
	"github.com/blackwell-systems/go-agents-book/code/mcpauth/servers"
	"github.com/blackwell-systems/go-agents-book/code/tracker"
)

// tag::body-test[]

// TestToolScopesReadsEveryBody: a token that may only read issues
// can't file one by writing the request so the scope check reads it
// one way and the SDK another. Each body below filed an issue before
// the check refused what it couldn't read.
func TestToolScopesReadsEveryBody(t *testing.T) {
	srv := httptest.NewUnstartedServer(nil)
	issuer := "http://" + srv.Listener.Addr().String()
	as, err := authserver.New(authserver.Config{Issuer: issuer,
		Resources: map[string][]string{issuer + "/mcp": {"issues:read", "issues:write"}}})
	if err != nil {
		t.Fatal(err)
	}
	issues, err := tracker.Open(filepath.Join(t.TempDir(), "issues.json"), time.Now)
	if err != nil {
		t.Fatal(err)
	}
	h, err := resource.NewServer(resource.Config{Resource: issuer + "/mcp",
		Issuer: issuer, JWKSURL: as.JWKSURL(), MCP: servers.Tracker(issues),
		ToolScopes: servers.TrackerScopes, Starting: []string{"issues:read"}})
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.Handle("/mcp", h)
	mux.Handle("/", as)
	srv.Config.Handler = mux
	srv.Start()
	t.Cleanup(srv.Close)
	tok, err := as.Mint("bob", "crash-triage", issuer+"/mcp", []string{"issues:read"})
	if err != nil {
		t.Fatal(err)
	}
	const file = `"name":"issue_file","arguments":{"title":"t","body":"b"}`
	post := func(body string) (int, string) {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost,
			issuer+"/mcp", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}
	for _, c := range []struct{ name, body string }{
		{"a batch", `[{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{` + file + `}}]`},
		{"method twice", `{"jsonrpc":"2.0","id":1,"method":"tools/list","method":"tools/call","params":{` + file + `}}`},
		{"name twice", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"issue_search",` + file + `}}`},
	} {
		if status, body := post(c.body); status != http.StatusBadRequest {
			t.Errorf("%s: %d %s", c.name, status, body)
		}
	}
	if status, _ := post(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{` + file + `}}`); status != http.StatusForbidden {
		t.Errorf("a plain call to issue_file: %d, want 403", status)
	}
	if n := len(issues.Search(tracker.Query{})); n != 0 {
		t.Errorf("%d issues filed with a read-only token", n)
	}
	if status, body := post(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"issue_search","arguments":{"phrase":"x"}}}`); status != http.StatusOK {
		t.Errorf("a search, which the token allows: %d %s", status, body)
	}
}

// end::body-test[]
