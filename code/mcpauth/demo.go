package main

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/modelcontextprotocol/go-sdk/oauthex"
)

// call calls tool and prints what came back.
func call(ctx context.Context, out io.Writer, s *mcp.ClientSession,
	tool string, args map[string]any) error {
	res, err := s.CallTool(ctx, &mcp.CallToolParams{Name: tool, Arguments: args})
	if err != nil {
		return fmt.Errorf("%s: %w", tool, err)
	}
	for _, c := range res.Content {
		if t, ok := c.(*mcp.TextContent); ok {
			fmt.Fprintf(out, "   %s: %s\n", tool, strings.TrimSpace(t.Text))
		}
	}
	return nil
}

// tag::replay[]

// replay sends the client's access token, issued for the first MCP
// server, to the second, as a server that passed tokens through would.
// The second server refuses it: the token's audience is the first.
func replay(ctx context.Context, out io.Writer,
	h *auth.AuthorizationCodeHandler, other string) error {
	ts, err := h.TokenSource(ctx)
	if err != nil {
		return fmt.Errorf("replay: %w", err)
	}
	tok, err := ts.Token()
	if err != nil {
		return fmt.Errorf("replay: %w", err)
	}
	body := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, other,
		strings.NewReader(body))
	if err != nil {
		return fmt.Errorf("replay: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+tok.AccessToken)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return fmt.Errorf("replay: %w", err)
	}
	defer resp.Body.Close()
	why, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
	fmt.Fprintf(out, "   other: %d %s\n", resp.StatusCode,
		strings.TrimSpace(string(why)))
	return nil
}

// end::replay[]

// visit is the user's browser: it opens authURL, where the user signs
// in and approves, and follows the redirect to the loopback callback.
func visit(ctx context.Context, browser *http.Client, authURL string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, authURL, nil)
	if err != nil {
		return fmt.Errorf("browser: %w", err)
	}
	resp, err := browser.Do(req)
	if err != nil {
		return fmt.Errorf("browser: %w", err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("browser: %s", resp.Status)
	}
	return nil
}

// A logger prints each HTTP request as one line: where it went, by
// the role of the server, and what came back, with the parts of the
// flow worth seeing. It never prints a token or a code.
type logger struct {
	out   io.Writer
	roles map[string]string // host:port to a name
}

func (l logger) RoundTrip(req *http.Request) (*http.Response, error) {
	method := rpcMethod(req)
	resp, err := http.DefaultTransport.RoundTrip(req)
	if err != nil {
		return nil, fmt.Errorf("round trip: %w", err)
	}
	line := fmt.Sprintf("   %-4s %-8s %s", req.Method,
		l.role(req.URL.Host), req.URL.Path)
	switch {
	case method != "":
		line += "  " + method
	case req.URL.Path == "/authorize":
		q := req.URL.Query()
		scopes := strings.Fields(q.Get("scope"))
		slices.Sort(scopes) // a set: the SDK sends it in map order
		line += fmt.Sprintf("  scope=%q resource=%s %s", strings.Join(scopes, " "),
			l.name(q.Get("resource")), q.Get("code_challenge_method"))
	case req.URL.Path == "/callback":
		line += "  with code, state, and iss=" + l.name(req.URL.Query().Get("iss"))
	}
	line += fmt.Sprintf("  -> %d", resp.StatusCode)
	if resp.StatusCode == http.StatusUnauthorized ||
		resp.StatusCode == http.StatusForbidden {
		line += " " + challenge(resp.Header.Values("WWW-Authenticate"))
	}
	fmt.Fprintln(l.out, line)
	return resp, nil
}

// rpcMethod returns the JSON-RPC method in req's body, and puts the
// body back.
func rpcMethod(req *http.Request) string {
	if req.Method != http.MethodPost || req.Body == nil ||
		req.URL.Path == "/token" {
		return ""
	}
	b, err := io.ReadAll(req.Body)
	if err != nil {
		return ""
	}
	req.Body = io.NopCloser(bytes.NewReader(b))
	var msg struct {
		Method string `json:"method"`
		Params struct {
			Name string `json:"name"`
		} `json:"params"`
	}
	if json.Unmarshal(b, &msg) != nil {
		return ""
	}
	if msg.Params.Name != "" {
		return msg.Method + " " + msg.Params.Name
	}
	return msg.Method
}

func (l logger) role(host string) string {
	if r, ok := l.roles[host]; ok {
		return r
	}
	return "?"
}

// name replaces the scheme and address in u with the server's role.
func (l logger) name(u string) string {
	p, err := url.Parse(u)
	if err != nil || p.Host == "" {
		return u
	}
	return l.role(p.Host) + p.Path
}

// challenge summarizes a WWW-Authenticate header.
func challenge(h []string) string {
	cs, err := oauthex.ParseWWWAuthenticate(h)
	if err != nil || len(cs) == 0 {
		return ""
	}
	p := cs[0].Params
	s := "scope=" + fmt.Sprintf("%q", p["scope"])
	if e := p["error"]; e != "" {
		s = e + " " + s
	}
	return s
}
