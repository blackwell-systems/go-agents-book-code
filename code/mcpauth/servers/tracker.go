// Package servers holds the MCP servers the examples protect: the
// book's issue tracker, and a refunds service for the gateway.
package servers

import (
	"cmp"
	"context"
	"fmt"
	"strings"

	"github.com/blackwell-systems/go-agents-book/code/tracker"
	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// tag::scopes[]

// TrackerScopes are the scopes this server defines. issues:read is
// what the server advertises for a first connection; issues:write is
// asked for only when a client calls the tool that needs it.
var TrackerScopes = map[string][]string{
	"issue_search": {"issues:read"},
	"issue_file":   {"issues:read", "issues:write"},
}

// end::scopes[]

// tag::tools[]

type searchArgs struct {
	Phrase string `json:"phrase" jsonschema:"text to find"`
}

type fileArgs struct {
	Title string `json:"title" jsonschema:"the problem in a line"`
	Body  string `json:"body" jsonschema:"cause, evidence, fix"`
}

// Tracker offers two of the book's issue tracker tools. The
// handlers know nothing of tokens: by the time a call reaches them,
// the middleware has checked who sent it and what they may do.
func Tracker(issues *tracker.Store) *mcp.Server {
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
