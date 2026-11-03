// Package resource is the resource server's side of MCP authorization:
// a token verifier, per-tool scopes, and a constructor for an MCP
// server that answers only requests carrying a token issued for it.
package resource

import (
	"fmt"
	"net/http"
	"net/url"

	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/modelcontextprotocol/go-sdk/oauthex"
)

// tag::server-config[]

// Config describes a protected MCP server.
type Config struct {
	Resource string // canonical URI, such as https://mcp.example.com/mcp
	Issuer   string // the one authorization server it trusts
	JWKSURL  string
	Client   *http.Client // for fetching the authorization server's keys
	MCP      *mcp.Server  // the server's tools

	// ToolScopes maps each tool to the scopes a call needs, and
	// Starting is the scopes a first connection needs: the least, as
	// the server's metadata advertises them.
	ToolScopes map[string][]string
	Starting   []string
}

// end::server-config[]

// tag::server[]

// NewServer returns the handler for an MCP server that only answers
// requests carrying an access token issued for it. It serves its
// Protected Resource Metadata (RFC 9728) at the well-known URI built
// from its own path, and every 401 and 403 points there. The server is
// stateless, as MCP is from 2026-07-28: every request stands alone and
// carries its own token, and a client that gives up on a call cancels
// the handler running it.
func NewServer(c Config) (http.Handler, error) {
	u, err := url.Parse(c.Resource)
	if err != nil || u.Path == "" {
		return nil, fmt.Errorf("server: resource %q needs a path",
			c.Resource)
	}
	wellKnown := "/.well-known/oauth-protected-resource" + u.Path
	metadataURL := u.Scheme + "://" + u.Host + wellKnown
	v := &Verifier{Issuer: c.Issuer, Resource: c.Resource,
		JWKSURL: c.JWKSURL, Client: c.Client}
	opts := &mcp.StreamableHTTPOptions{Stateless: true,
		PropagateRequestCancellation: true}
	var h http.Handler = mcp.NewStreamableHTTPHandler(
		func(*http.Request) *mcp.Server { return c.MCP }, opts)
	h = ToolScopes(c.ToolScopes, metadataURL)(h)
	h = auth.RequireBearerToken(v.Verify, &auth.RequireBearerTokenOptions{
		ResourceMetadataURL: metadataURL, Scopes: c.Starting})(h)
	mux := http.NewServeMux()
	meta := auth.ProtectedResourceMetadataHandler(
		Metadata(c.Resource, c.Issuer, c.Starting))
	mux.Handle("GET "+wellKnown, meta)
	mux.Handle(u.Path, h)
	return mux, nil
}

// end::server[]

// tag::prm[]

// Metadata is the server's Protected Resource Metadata. Its resource
// must be the URL clients call, byte for byte, or they reject it (RFC
// 9728, section 3.3). scopes_supported is the least a client needs to
// start.
func Metadata(resource, issuer string,
	starting []string) *oauthex.ProtectedResourceMetadata {
	return &oauthex.ProtectedResourceMetadata{
		Resource:               resource,
		AuthorizationServers:   []string{issuer},
		ScopesSupported:        starting,
		BearerMethodsSupported: []string{"header"},
	}
}

// end::prm[]
