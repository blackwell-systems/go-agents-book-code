// Package gateway is an MCP gateway: one MCP server that agents
// connect to, in front of the MCP servers that do the work. It decides
// every tool call against a policy, publishes only the tools an
// operator pinned, trades the agent's token for a narrow one for each
// upstream, writes an audit log that shows tampering, and can revoke a
// user, an agent, or a tool at once, cancelling calls in flight.
package gateway

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"

	"github.com/blackwell-systems/go-agents-book/code/mcpauth/resource"
	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// tag::config[]

// Config describes a gateway.
type Config struct {
	Resource string // the gateway's MCP endpoint, the audience of agents' tokens
	Issuer   string // the authorization server agents and upstreams trust
	JWKSURL  string
	Client   *http.Client // for keys and for calling upstreams

	Broker *Broker
	Policy *Policy
	Pins   []Pin
	Audit  *Log
}

// end::config[]

// The scopes the gateway defines: agents need gateway:tools to call
// tools through it, and operators need gateway:admin for the admin API.
const (
	ScopeTools = "gateway:tools"
	ScopeAdmin = "gateway:admin"
)

// Gateway is an MCP gateway; it is an http.Handler.
type Gateway struct {
	cfg  Config
	pins map[string]Pin // by published name
	mux  *http.ServeMux

	mu       sync.Mutex
	inflight map[*call]struct{}
}

// A call is a tool call in flight, which a revocation can cancel.
type call struct {
	user, agent, tool string
	cancel            context.CancelCauseFunc
}

// tag::new[]

// New returns a gateway for c. Agents reach its tools at c.Resource's
// path, and operators its admin API under /admin/. Both take only
// tokens issued for the gateway, and each needs its own scope.
func New(c Config) (*Gateway, error) {
	u, err := url.Parse(c.Resource)
	if err != nil || u.Path == "" {
		return nil, fmt.Errorf("gateway: resource %q needs a path", c.Resource)
	}
	g := &Gateway{cfg: c, pins: map[string]Pin{},
		inflight: map[*call]struct{}{}, mux: http.NewServeMux()}
	s := mcp.NewServer(&mcp.Implementation{Name: "gateway",
		Version: "0.1"}, nil)
	for _, p := range c.Pins {
		def := *p.Def
		def.Name = p.Name
		s.AddTool(&def, g.proxy(p)) // <1>
		g.pins[p.Name] = p
	}
	s.AddReceivingMiddleware(g.filterList) // <2>
	wellKnown := "/.well-known/oauth-protected-resource" + u.Path
	metadataURL := u.Scheme + "://" + u.Host + wellKnown
	v := &resource.Verifier{Issuer: c.Issuer, Resource: c.Resource,
		JWKSURL: c.JWKSURL, Client: c.Client}
	need := func(scope string) func(http.Handler) http.Handler {
		return auth.RequireBearerToken(v.Verify, &auth.RequireBearerTokenOptions{
			ResourceMetadataURL: metadataURL, Scopes: []string{scope}})
	}
	tools := mcp.NewStreamableHTTPHandler(
		func(*http.Request) *mcp.Server { return s },
		&mcp.StreamableHTTPOptions{Stateless: true}) // <3>
	g.mux.Handle(u.Path, need(ScopeTools)(tools))
	g.mux.Handle("/admin/", need(ScopeAdmin)(g.admin()))
	g.mux.Handle("GET "+wellKnown, auth.ProtectedResourceMetadataHandler(
		resource.Metadata(c.Resource, c.Issuer, []string{ScopeTools})))
	return g, nil
}

// end::new[]

func (g *Gateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	g.mux.ServeHTTP(w, r)
}

// tag::filter[]

// filterList takes the tools the policy denies out of each tools/list
// answer, so an agent's model is never shown a tool its user's agent
// may not call. Hiding a tool is for the model's sake; the proxy
// still decides every call.
func (g *Gateway) filterList(next mcp.MethodHandler) mcp.MethodHandler {
	return func(ctx context.Context, method string,
		req mcp.Request) (mcp.Result, error) {
		res, err := next(ctx, method, req)
		list, ok := res.(*mcp.ListToolsResult)
		if err != nil || !ok {
			return res, err
		}
		user, agent := who(req.GetExtra().TokenInfo)
		list.Tools = slices.DeleteFunc(list.Tools, func(t *mcp.Tool) bool {
			return !g.cfg.Policy.Decide(user, agent, t.Name).Allow
		})
		return list, nil
	}
}

// end::filter[]

// tag::proxy[]

// proxy returns the handler for pinned tool p: decide, forward, and
// write down what happened, every time.
func (g *Gateway) proxy(p Pin) mcp.ToolHandler {
	return func(ctx context.Context,
		req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		user, agent := who(req.Extra.TokenInfo)
		e := Entry{User: user, Agent: agent, Action: "call", Tool: p.Name,
			Args: digest(req.Params.Arguments)}
		ctx, done := g.track(ctx, user, agent, p.Name) // <1>
		defer done()
		d := g.cfg.Policy.Decide(user, agent, p.Name) // <2>
		e.Rule = d.Rule
		if !d.Allow {
			e.Result, e.Reason = "denied", d.Why
			g.cfg.Audit.Append(e)
			return refused("denied: " + d.Why), nil
		}
		res, err := g.forward(ctx, req, p)
		if errors.Is(err, context.Canceled) {
			err = context.Cause(ctx) // <3>
		}
		switch {
		case err != nil:
			e.Result, e.Reason = "failed", err.Error()
		case res.IsError:
			e.Result = "tool error"
		default:
			e.Result = "ok"
		}
		g.cfg.Audit.Append(e)
		if err != nil {
			return refused(err.Error()), nil
		}
		return res, nil
	}
}

// end::proxy[]

// tag::forward[]

// forward makes the call upstream: it trades the agent's token for one
// issued for the upstream with the pin's scopes, checks that the tool
// is still the one the operator approved, and calls it.
func (g *Gateway) forward(ctx context.Context, req *mcp.CallToolRequest,
	p Pin) (*mcp.CallToolResult, error) {
	subject, ok := bearer(req.Extra.Header)
	if !ok {
		return nil, errors.New("no bearer token")
	}
	ctx, stop := detach(ctx) // <1>
	defer stop()
	tok, err := g.cfg.Broker.Token(ctx, subject, p.Upstream, p.Scopes) // <2>
	if err != nil {
		return nil, err
	}
	c := mcp.NewClient(&mcp.Implementation{Name: "gateway",
		Version: "0.1"}, nil)
	cs, err := c.Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint: p.Upstream, HTTPClient: withToken(g.cfg.Client, tok),
		DisableStandaloneSSE: true}, nil)
	if err != nil {
		return nil, fmt.Errorf("upstream: %w", err)
	}
	defer cs.Close()
	if err := g.checkPin(ctx, cs, p); err != nil { // <3>
		return nil, err
	}
	res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: p.Tool,
		Arguments: req.Params.Arguments})
	if err != nil {
		return nil, fmt.Errorf("upstream: %w", err)
	}
	return res, nil
}

// end::forward[]

// detach returns a context that is cancelled with ctx, with its cause,
// but carries none of its values. The context of a request the gateway
// is serving holds the MCP SDK's values for that request, such as the
// protocol version the agent asked for, and a client making a request
// upstream must not pick them up.
func detach(ctx context.Context) (context.Context, func()) {
	out, cancel := context.WithCancelCause(context.Background())
	stop := context.AfterFunc(ctx, func() { cancel(context.Cause(ctx)) })
	return out, func() { stop(); cancel(nil) }
}

// tag::check-pin[]

// checkPin compares the upstream's definition of p's tool with the one
// the operator approved. When they differ, the gateway quarantines the
// tool: it revokes it for everyone, until an operator looks at the new
// definition and approves it.
func (g *Gateway) checkPin(ctx context.Context, cs *mcp.ClientSession,
	p Pin) error {
	for t, err := range cs.Tools(ctx, nil) {
		if err != nil {
			return fmt.Errorf("upstream: %w", err)
		}
		if t.Name != p.Tool {
			continue
		}
		sum, err := Digest(t)
		if err != nil {
			return err
		}
		if sum == p.Sum {
			return nil
		}
		const why = "definition changed since approval"
		if err := g.Revoke("tool", p.Name, why); err != nil {
			return err
		}
		g.cfg.Audit.Append(Entry{Agent: "gateway", Action: "quarantine", Tool: p.Name,
			Result: "ok", Reason: why})
		return errors.New("quarantined: " + why)
	}
	return errors.New("the upstream no longer offers this tool")
}

// end::check-pin[]

// tag::revoke[]

// Revoke is the kill switch. From now on the policy denies kind id (a
// user, an agent, or a tool), and every call already running for it is
// cancelled.
func (g *Gateway) Revoke(kind, id, why string) error {
	if err := g.cfg.Policy.Revoke(kind, id, why); err != nil {
		return err
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	for c := range g.inflight {
		if kind == "user" && c.user == id || kind == "agent" &&
			c.agent == id || kind == "tool" && c.tool == id {
			c.cancel(errors.New("revoked: " + why))
		}
	}
	return nil
}

// track registers a call as in flight until done is called. A call
// registers before the policy decides it, so a revocation either comes
// first, and the policy denies the call, or comes after and cancels it.
func (g *Gateway) track(ctx context.Context,
	user, agent, tool string) (context.Context, func()) {
	ctx, cancel := context.WithCancelCause(ctx)
	c := &call{user: user, agent: agent, tool: tool, cancel: cancel}
	g.mu.Lock()
	g.inflight[c] = struct{}{}
	g.mu.Unlock()
	return ctx, func() {
		g.mu.Lock()
		delete(g.inflight, c)
		g.mu.Unlock()
		cancel(nil)
	}
}

// end::revoke[]

// Pins returns the pinned tools, sorted by name.
func (g *Gateway) Pins() []Pin {
	var ps []Pin
	for _, n := range slices.Sorted(maps.Keys(g.pins)) {
		ps = append(ps, g.pins[n])
	}
	return ps
}

// who is the user and the agent behind a request: the token's subject,
// and the client it was issued to.
func who(info *auth.TokenInfo) (user, agent string) {
	if info == nil {
		return "", ""
	}
	agent, _ = info.Extra["client_id"].(string)
	return info.UserID, agent
}

func bearer(h http.Header) (string, bool) {
	scheme, tok, ok := strings.Cut(h.Get("Authorization"), " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") || tok == "" {
		return "", false
	}
	return tok, true
}

// refused is a tool result the agent's model can read and recover
// from, rather than a protocol error.
func refused(why string) *mcp.CallToolResult {
	return &mcp.CallToolResult{IsError: true,
		Content: []mcp.Content{&mcp.TextContent{Text: why}}}
}

// withToken returns a client that sends tok on every request.
func withToken(c *http.Client, tok string) *http.Client {
	base := http.DefaultTransport
	if c != nil && c.Transport != nil {
		base = c.Transport
	}
	return &http.Client{Transport: bearerTransport{tok, base}}
}

type bearerTransport struct {
	token string
	base  http.RoundTripper
}

func (t bearerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+t.token)
	return t.base.RoundTrip(r) //nolint:wrapcheck // a transport passes errors through
}
