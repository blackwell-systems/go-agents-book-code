package servers

import (
	"encoding/json/v2"
	"net/http"
	"time"

	"github.com/modelcontextprotocol/go-sdk/auth"
)

// An Event is one entry in a calendar.
type Event struct {
	Start time.Time `json:"start"`
	Title string    `json:"title"`
}

// Calendar is a third-party calendar API, which users connect to the
// agent service: GET /events returns the caller's events. verify
// checks access tokens, which need calendar:read; events holds each
// user's calendar, by token subject.
func Calendar(verify auth.TokenVerifier, metadataURL string,
	events map[string][]Event) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /events", func(w http.ResponseWriter, r *http.Request) {
		user := auth.TokenInfoFromContext(r.Context()).UserID
		w.Header().Set("Content-Type", "application/json")
		_ = json.MarshalWrite(w, events[user])
	})
	return auth.RequireBearerToken(verify, &auth.RequireBearerTokenOptions{
		ResourceMetadataURL: metadataURL, Scopes: []string{"calendar:read"}})(mux)
}
