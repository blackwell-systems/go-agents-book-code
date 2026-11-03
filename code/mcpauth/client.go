package main

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"time"

	"github.com/modelcontextprotocol/go-sdk/auth"
)

// tag::client-config[]

// NewOAuthHandler returns the SDK's authorization code handler for a
// client identified by a Client ID Metadata Document: clientID is the
// HTTPS URL of that document, and redirect is a loopback URL listed in
// it. On a 401 or a 403 with insufficient_scope, the SDK discovers the
// authorization server, sends the user there with PKCE and the
// resource parameter, checks the iss in the response, and redeems the
// code; fetch is the part only the application can do, getting the
// user to the authorization URL and the code back.
func NewOAuthHandler(clientID, redirect string,
	fetch auth.AuthorizationCodeFetcher,
	c *http.Client) (*auth.AuthorizationCodeHandler, error) {
	cimd := &auth.ClientIDMetadataDocumentConfig{URL: clientID}
	h, err := auth.NewAuthorizationCodeHandler(
		&auth.AuthorizationCodeHandlerConfig{
			ClientIDMetadataDocumentConfig: cimd,
			RedirectURL:                    redirect,
			AuthorizationCodeFetcher:       fetch,
			Client:                         c,
		})
	if err != nil {
		return nil, fmt.Errorf("oauth handler: %w", err)
	}
	return h, nil
}

// end::client-config[]

// tag::client-metadata[]

// ClientMetadata serves a Client ID Metadata Document: the JSON an
// authorization server fetches from the URL a client uses as its
// client_id. In production it is a static file on the client's own
// HTTPS site; its client_id must be that URL exactly.
func ClientMetadata(clientID, name string,
	redirects []string) http.Handler {
	doc := map[string]any{
		"client_id":                  clientID,
		"client_name":                name,
		"redirect_uris":              redirects,
		"grant_types":                []string{"authorization_code"},
		"response_types":             []string{"code"},
		"token_endpoint_auth_method": "none", // a public client: no secret
	}
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.MarshalWrite(w, doc)
	})
}

// end::client-metadata[]

// tag::loopback[]

// LoopbackFetcher returns an AuthorizationCodeFetcher for a program on
// the user's machine: it listens on the redirect URL's loopback
// address, has open send the user's browser to the authorization URL,
// and waits for the one redirect that comes back. The SDK checks state
// and iss; an error response is reported without its description,
// since the spec forbids acting on or showing an error whose issuer
// hasn't been checked.
func LoopbackFetcher(redirect string,
	open func(authURL string) error) auth.AuthorizationCodeFetcher {
	return func(ctx context.Context,
		args *auth.AuthorizationArgs) (*auth.AuthorizationResult, error) {
		u, err := url.Parse(redirect)
		if err != nil {
			return nil, fmt.Errorf("loopback: %w", err)
		}
		ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", u.Host)
		if err != nil {
			return nil, fmt.Errorf("loopback: %w", err)
		}
		got := make(chan url.Values, 1)
		callback := func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != u.Path {
				http.NotFound(w, r)
				return
			}
			select {
			case got <- r.URL.Query(): // the first redirect only
			default:
			}
			fmt.Fprintln(w, "Done. You can close this tab.")
		}
		srv := &http.Server{Handler: http.HandlerFunc(callback),
			ReadHeaderTimeout: 5 * time.Second}
		go srv.Serve(ln) //nolint:errcheck // stopped by Shutdown below
		defer func() { _ = srv.Shutdown(context.WithoutCancel(ctx)) }()
		if err := open(args.URL); err != nil {
			return nil, fmt.Errorf("loopback: open browser: %w", err)
		}
		select {
		case q := <-got:
			if q.Get("error") != "" {
				return nil, errNotGranted
			}
			return &auth.AuthorizationResult{Code: q.Get("code"),
				State: q.Get("state"), Iss: q.Get("iss")}, nil
		case <-ctx.Done():
			return nil, fmt.Errorf("loopback: %w", ctx.Err())
		}
	}
}

// end::loopback[]

var errNotGranted = errors.New("loopback: authorization was not granted")
