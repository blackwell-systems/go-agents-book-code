// Command mcpauth runs MCP authorization end to end on one machine, with
// no API key and no network: an authorization server, two MCP servers
// that each accept only tokens issued for them, a client identified by
// a Client ID Metadata Document, and a stand-in for the user's browser.
// It prints every HTTP request the flow makes, then files an issue
// after stepping up from read to write access, and replays the token at
// the other server to show it refused. It is its own module, so the
// book's main module stays free of dependencies.
package main

import (
	"context"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/blackwell-systems/go-agents-book/code/mcpauth/authserver"
	"github.com/blackwell-systems/go-agents-book/code/tracker"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func main() {
	if err := run(context.Background(), os.Stdout); err != nil {
		log.Fatal(err)
	}
}

// A world is everything the flow needs, on loopback addresses.
type world struct {
	issuer, resource, other string // URLs: auth server, MCP server, second MCP server
	clientID, redirect      string
	as                      *authserver.Server
	stop                    func()
}

// tag::run[]

func run(ctx context.Context, out io.Writer) error {
	w, err := newWorld(out)
	if err != nil {
		return err
	}
	defer w.stop()
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	logged := &http.Client{Transport: logger{out, w.roles()}}
	browser := &http.Client{Transport: logger{out, w.roles()}}
	open := func(u string) error { return visit(ctx, browser, u) }
	h, err := NewOAuthHandler(w.clientID, w.redirect,
		LoopbackFetcher(w.redirect, open), logged)
	if err != nil {
		return err
	}
	client := mcp.NewClient(&mcp.Implementation{Name: "demo", Version: "1"}, nil)
	fmt.Fprintln(out, "1. Connect with no token")
	session, err := client.Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint: w.resource, HTTPClient: logged, OAuthHandler: h,
		DisableStandaloneSSE: true}, nil)
	if err != nil {
		return fmt.Errorf("connect: %w", err)
	}
	closed := false
	defer func() {
		if !closed {
			session.Close()
		}
	}()

	fmt.Fprintln(out, "\n2. Search, which issues:read allows")
	if err := call(ctx, out, session, "issue_search",
		map[string]any{"phrase": "panic"}); err != nil {
		return err
	}
	fmt.Fprintln(out, "\n3. File an issue, which needs issues:write too")
	if err := call(ctx, out, session, "issue_file", map[string]any{
		"title": "parseBearer panics on an empty header",
		"body":  "index out of range in auth.go; reproducer attached"}); err != nil {
		return err
	}
	fmt.Fprintln(out, "\n4. Replay the token at another MCP server")
	if err := replay(ctx, out, h, w.other); err != nil {
		return err
	}
	fmt.Fprintln(out, "\n5. End the session")
	closed = true
	if err := session.Close(); err != nil {
		return fmt.Errorf("close: %w", err)
	}
	return nil
}

// end::run[]

// newWorld starts the servers. The client's website, which hosts its
// metadata document, is the one HTTPS server, since a client_id must
// be an HTTPS URL; the authorization server trusts its test certificate.
func newWorld(out io.Writer) (*world, error) {
	dir, err := os.MkdirTemp("", "mcpauth")
	if err != nil {
		return nil, fmt.Errorf("world: %w", err)
	}
	issues, err := tracker.Open(filepath.Join(dir, "issues.json"), time.Now)
	if err != nil {
		return nil, fmt.Errorf("world: %w", err)
	}
	if _, err := issues.Create("Panic in the reminder scheduler",
		"nil map in schedule.go", nil, ""); err != nil {
		return nil, fmt.Errorf("world: %w", err)
	}
	asLn, mcpLn, otherLn := listen(), listen(), listen()
	redirectPort := listen()
	w := &world{issuer: "http://" + asLn.Addr().String(),
		resource: "http://" + mcpLn.Addr().String() + "/mcp",
		other:    "http://" + otherLn.Addr().String() + "/mcp",
		redirect: "http://" + redirectPort.Addr().String() + "/callback"}
	redirectPort.Close() // the loopback fetcher listens there when needed

	site := httptest.NewUnstartedServer(nil)
	site.StartTLS()
	w.clientID = site.URL + "/client.json"
	doc := ClientMetadata(w.clientID, "Demo agent", []string{w.redirect})
	site.Config.Handler = http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(out, "   %-4s %-8s %s  (the authorization server checks the"+
			" client)\n", r.Method, "client", r.URL.Path)
		doc.ServeHTTP(rw, r)
	})

	w.as, err = authserver.New(authserver.Config{Issuer: w.issuer,
		Resources: map[string][]string{
			w.resource: {"issues:read", "issues:write"},
			w.other:    {"issues:read", "issues:write"}},
		MetadataClient: site.Client(), User: "reader@example.com"})
	if err != nil {
		return nil, fmt.Errorf("world: %w", err)
	}
	var servers []*http.Server
	serve := func(ln net.Listener, h http.Handler) {
		s := &http.Server{Handler: h, ReadHeaderTimeout: 5 * time.Second}
		servers = append(servers, s)
		go s.Serve(ln) //nolint:errcheck // stopped by Close
	}
	serve(asLn, w.as)
	for _, l := range []struct {
		ln       net.Listener
		resource string
	}{{mcpLn, w.resource}, {otherLn, w.other}} {
		h, err := NewServer(ServerConfig{Resource: l.resource,
			Issuer: w.issuer, JWKSURL: w.as.JWKSURL(), Issues: issues})
		if err != nil {
			return nil, err
		}
		serve(l.ln, h)
	}
	fmt.Fprintln(out, "In the log: auth is the authorization server, mcp and"+
		" other are\ntwo MCP servers, client is the client's website, and"+
		" loopback is\nwhere the client receives the browser's redirect.")
	fmt.Fprintln(out)
	w.stop = func() {
		for _, s := range servers {
			s.Close()
		}
		site.Close()
		os.RemoveAll(dir)
	}
	return w, nil
}

func listen() net.Listener {
	ln, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		log.Fatal(err)
	}
	return ln
}

// roles names each address for the log.
func (w *world) roles() map[string]string {
	host := func(u string) string {
		return strings.SplitN(strings.TrimPrefix(u, "http://"), "/", 2)[0]
	}
	return map[string]string{host(w.issuer): "auth", host(w.resource): "mcp",
		host(w.other): "other", host(w.redirect): "loopback"}
}
