package gateway

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"maps"
	"net/http"
	"slices"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// tag::pin[]

// A Pin is a tool an operator approved: the upstream that serves it,
// the scopes a call needs there, and the definition as it was when
// approved, with its digest. The gateway publishes pinned tools only,
// so a tool an upstream adds later reaches no agent until approved.
type Pin struct {
	Name     string    // what the gateway publishes: upstream.tool
	Upstream string    // the upstream's MCP endpoint, its resource URI
	Tool     string    // the tool's name upstream
	Scopes   []string  // what the gateway asks for to call it
	Def      *mcp.Tool // the definition approved
	Sum      string    // Digest(Def)
}

// end::pin[]

// tag::approve[]

// Approve connects to an upstream, as the operator's client hc, and
// pins the tools named in scopes, each with the scopes a call needs.
// It fails if any of them is missing, so a typo can't leave a tool
// out without anyone noticing.
func Approve(ctx context.Context, name, endpoint string, hc *http.Client,
	scopes map[string][]string) ([]Pin, error) {
	c := mcp.NewClient(&mcp.Implementation{Name: "gateway-operator",
		Version: "0.1"}, nil)
	cs, err := c.Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint: endpoint, HTTPClient: hc, DisableStandaloneSSE: true}, nil)
	if err != nil {
		return nil, fmt.Errorf("approve %s: %w", name, err)
	}
	defer cs.Close()
	var pins []Pin
	for t, err := range cs.Tools(ctx, nil) {
		if err != nil {
			return nil, fmt.Errorf("approve %s: %w", name, err)
		}
		need, ok := scopes[t.Name]
		if !ok {
			continue // not approved: never published
		}
		sum, err := Digest(t)
		if err != nil {
			return nil, err
		}
		pins = append(pins, Pin{Name: name + "." + t.Name,
			Upstream: endpoint, Tool: t.Name, Scopes: need, Def: t, Sum: sum})
	}
	for _, t := range slices.Sorted(maps.Keys(scopes)) {
		if !slices.ContainsFunc(pins, func(p Pin) bool { return p.Tool == t }) {
			return nil, fmt.Errorf("approve %s: no tool %q upstream", name, t)
		}
	}
	return pins, nil
}

// end::approve[]

// tag::digest[]

// Digest is the SHA-256 of a tool definition in canonical JSON (RFC
// 8785), so the same definition sent with its keys in another order
// has the same digest, and any change to its name, description,
// schemas, or annotations gives another.
func Digest(t *mcp.Tool) (string, error) {
	def := *t
	def.Meta = nil // metadata, not part of what the model reads
	b, err := json.Marshal(&def)
	if err != nil {
		return "", fmt.Errorf("digest %s: %w", t.Name, err)
	}
	v := jsontext.Value(b)
	if err := v.Canonicalize(); err != nil {
		return "", fmt.Errorf("digest %s: %w", t.Name, err)
	}
	sum := sha256.Sum256(v)
	return hex.EncodeToString(sum[:]), nil
}

// end::digest[]
