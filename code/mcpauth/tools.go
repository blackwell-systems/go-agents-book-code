package main

import (
	"fmt"
	"net/http"

	"github.com/blackwell-systems/go-agents-book/code/mcpauth/resource"
	"github.com/blackwell-systems/go-agents-book/code/mcpauth/servers"
	"github.com/blackwell-systems/go-agents-book/code/tracker"
)

// tag::tracker-server[]

// trackerServer is the protected issue tracker: its tools, and the
// scopes each needs.
func trackerServer(resourceURL, issuer, jwksURL string,
	issues *tracker.Store) (http.Handler, error) {
	h, err := resource.NewServer(resource.Config{Resource: resourceURL,
		Issuer: issuer, JWKSURL: jwksURL, MCP: servers.Tracker(issues),
		ToolScopes: servers.TrackerScopes, Starting: []string{"issues:read"}})
	if err != nil {
		return nil, fmt.Errorf("tracker server: %w", err)
	}
	return h, nil
}

// end::tracker-server[]
