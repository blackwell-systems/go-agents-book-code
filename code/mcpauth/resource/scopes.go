package resource

import (
	"bytes"
	"encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/auth"
)

// tag::tool-scopes[]

// ToolScopes returns middleware that checks each tools/call request
// against the scopes its tool needs. The SDK's RequireBearerToken
// checks one set of scopes for the whole endpoint; this goes inside it,
// so reading issues and filing one can need different grants. A token
// without a tool's scopes gets 403 with the challenge the MCP spec
// describes, naming every scope the call needs, which is what a client
// needs to step up. A tool with no entry is refused: the policy fails
// closed.
func ToolScopes(need map[string][]string,
	metadataURL string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter,
			r *http.Request) {
			tool, ok, err := calledTool(w, r)
			if err != nil {
				http.Error(w, "bad request body", http.StatusBadRequest)
				return
			}
			if !ok { // not a tool call: the endpoint's scopes suffice
				next.ServeHTTP(w, r)
				return
			}
			want, listed := need[tool]
			info := auth.TokenInfoFromContext(r.Context())
			if listed && info != nil && hasAll(info.Scopes, want) {
				next.ServeHTTP(w, r)
				return
			}
			w.Header().Set("WWW-Authenticate", fmt.Sprintf(
				`Bearer error="insufficient_scope", scope=%q, `+
					`resource_metadata=%q`, strings.Join(want, " "),
				metadataURL))
			http.Error(w, "insufficient scope for "+tool,
				http.StatusForbidden)
		})
	}
}

// end::tool-scopes[]

// tag::called-tool[]

// calledTool reports the tool a JSON-RPC tools/call request names. It
// reads the body, up to a limit, and puts it back for the next handler.
//
// A body it can't read as exactly one JSON-RPC object is an error, not
// "no tool call": the SDK's decoder reads some bodies this one refuses,
// and a check that waves those through can be walked around. A batch
// (a JSON array, which the SDK accepts below protocol 2025-06-18) and
// a body with a key twice ("name":"issue_search","name":"issue_file",
// where the SDK keeps the last) both got a tool call past the check
// before this rule.
func calledTool(w http.ResponseWriter, r *http.Request) (string, bool, error) {
	if r.Method != http.MethodPost {
		return "", false, nil
	}
	b, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 4<<20))
	if err != nil {
		return "", false, fmt.Errorf("read body: %w", err)
	}
	r.Body = io.NopCloser(bytes.NewReader(b))
	var msg struct {
		Method string `json:"method"`
		Params struct {
			Name string `json:"name"`
		} `json:"params"`
	}
	// encoding/json/v2 refuses duplicate keys and anything but one
	// value; the struct refuses a body that isn't an object.
	if err := json.Unmarshal(b, &msg); err != nil {
		return "", false, fmt.Errorf("not one JSON-RPC message: %w", err)
	}
	return msg.Params.Name, msg.Method == "tools/call", nil
}

// end::called-tool[]

func hasAll(have, want []string) bool {
	for _, s := range want {
		if !slices.Contains(have, s) {
			return false
		}
	}
	return true
}
