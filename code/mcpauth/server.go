package main

import (
	"cmp"
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/blackwell-systems/go-agents-book/code/tracker"
	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/modelcontextprotocol/go-sdk/oauthex"
)

// tag::scopes[]

// The scopes this server defines. issues:read is what the server
// advertises for a first connection; issues:write is asked for only
// when a client calls the tool that needs it.
var toolScopes = map[string][]string{
	"issue_search": {"issues:read"},
	"issue_file":   {"issues:read", "issues:write"},
}

// end::scopes[]

// tag::server-config[]

// ServerConfig describes a protected MCP server.
type ServerConfig struct {
	Resource string // canonical URI, such as https://mcp.example.com/mcp
	Issuer   string // the one authorization server it trusts
	JWKSURL  string
	Client   *http.Client // for fetching the authorization server's keys
	Issues   *tracker.Store
}

// end::server-config[]

// tag::server[]

// NewServer returns the handler for an MCP server that only answers
// requests carrying an access token issued for it. It serves its
// Protected Resource Metadata (RFC 9728) at the well-known URI built
// from its own path, and every 401 and 403 points there.
func NewServer(c ServerConfig) (http.Handler, error) {
	u, err := url.Parse(c.Resource)
	if err != nil || u.Path == "" {
		return nil, fmt.Errorf("server: resource %q needs a path",
			c.Resource)
	}
	wellKnown := "/.well-known/oauth-protected-resource" + u.Path
	metadataURL := u.Scheme + "://" + u.Host + wellKnown
	prm := prmFor(c.Resource, c.Issuer)
	v := &Verifier{Issuer: c.Issuer, Resource: c.Resource,
		JWKSURL: c.JWKSURL, Client: c.Client}
	server := newMCPServer(c.Issues)
	var h http.Handler = mcp.NewStreamableHTTPHandler(
		func(*http.Request) *mcp.Server { return server }, nil)
	h = ToolScopes(toolScopes, metadataURL)(h)
	h = auth.RequireBearerToken(v.Verify, &auth.RequireBearerTokenOptions{
		ResourceMetadataURL: metadataURL,
		Scopes:              []string{"issues:read"}})(h)
	mux := http.NewServeMux()
	meta := auth.ProtectedResourceMetadataHandler(prm)
	mux.Handle("GET "+wellKnown, meta)
	mux.Handle(u.Path, h)
	return mux, nil
}

// end::server[]

// tag::prm[]

// prmFor is the server's Protected Resource Metadata. Its resource must
// be the URL clients call, byte for byte, or they reject it (RFC 9728,
// section 3.3). scopes_supported is the least a client needs to start.
func prmFor(resource, issuer string) *oauthex.ProtectedResourceMetadata {
	return &oauthex.ProtectedResourceMetadata{
		Resource:               resource,
		AuthorizationServers:   []string{issuer},
		ScopesSupported:        []string{"issues:read"},
		BearerMethodsSupported: []string{"header"},
	}
}

// end::prm[]

// tag::tools[]

type searchArgs struct {
	Phrase string `json:"phrase" jsonschema:"text to find"`
}

type fileArgs struct {
	Title string `json:"title" jsonschema:"the problem in a line"`
	Body  string `json:"body" jsonschema:"cause, evidence, fix"`
}

// newMCPServer offers two of the book's issue tracker tools. The
// handlers know nothing of tokens: by the time a call reaches them,
// the middleware has checked who sent it and what they may do.
func newMCPServer(issues *tracker.Store) *mcp.Server {
	s := mcp.NewServer(&mcp.Implementation{Name: "tracker",
		Version: "0.1"}, nil)
	mcp.AddTool(s, &mcp.Tool{Name: "issue_search",
		Description: "List the open issues that contain a phrase.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true}},
		func(_ context.Context, _ *mcp.CallToolRequest,
			a searchArgs) (*mcp.CallToolResult, any, error) {
			var b strings.Builder
			q := tracker.Query{Text: a.Phrase, Status: "open"}
			for _, is := range issues.Search(q) {
				fmt.Fprintf(&b, "#%d %s\n", is.ID, is.Title)
			}
			return text(cmp.Or(b.String(), "no open issue matches")), nil, nil
		})
	mcp.AddTool(s, &mcp.Tool{Name: "issue_file",
		Description: "File a new issue."},
		func(ctx context.Context, _ *mcp.CallToolRequest,
			a fileArgs) (*mcp.CallToolResult, any, error) {
			is, err := issues.Create(a.Title, a.Body, nil, "")
			if err != nil {
				return nil, nil, fmt.Errorf("issue_file: %w", err)
			}
			who := auth.TokenInfoFromContext(ctx).UserID
			return text(fmt.Sprintf("filed #%d for %s", is.ID, who)), nil, nil
		})
	return s
}

// end::tools[]

func text(s string) *mcp.CallToolResult {
	return &mcp.CallToolResult{
		Content: []mcp.Content{&mcp.TextContent{Text: s}}}
}
