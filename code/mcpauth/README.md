# MCP authorization

An MCP server that only answers requests carrying an access token issued for it, and an MCP client that gets one, following the MCP authorization specification of 2026-07-28: Protected Resource Metadata (RFC 9728), PKCE with S256, the `resource` parameter (RFC 8707), the `iss` check on the authorization response (RFC 9207), Client ID Metadata Documents, and step-up when a tool needs a scope the token lacks.
The MCP transport and the client's authorization flow come from the official MCP Go SDK; token verification and per-tool scopes are the code here, since the SDK leaves the first to the server and does the second for a whole endpoint only.

It is its own module, so the book's main module stays free of dependencies.

| File | What it holds |
| --- | --- |
| `verify.go` | `Verifier`: checks a JWT access token (RFC 9068): ES256 only, `typ` `at+jwt`, issuer, audience, expiry, and a key fetched again when a new key ID appears |
| `scopes.go` | `ToolScopes`: middleware that checks each `tools/call` against the scopes its tool needs, and answers with the `insufficient_scope` challenge a client steps up from |
| `server.go` | `NewServer`: the protected MCP server, its Protected Resource Metadata, and two issue tracker tools |
| `client.go` | `NewOAuthHandler`, `ClientMetadata`, and `LoopbackFetcher`: the client's side |
| `authserver/` | A small authorization server for tests and the demo, not for production |
| `main.go`, `demo.go` | The demo, which prints every HTTP request of the flow |

## Run it

From this directory, with no API key and no network beyond the local machine:

```console
$ go run .
```

The output is in `testdata/demo.txt`: discovery, authorization with PKCE and the resource parameter, a search with `issues:read`, a step-up to `issues:write` to file an issue, and the token refused at a second MCP server because its audience is the first.

## Test it

```console
$ go test -race ./...
```

`TestVerifyRefuses` covers the tokens a server must refuse: for another resource, from another issuer, expired, without an expiry, an ID token, `alg` `none`, HS256 keyed with the public key, and signed by another key.
`TestStepUp` shows why `ToolScopes` exists: with the SDK's middleware alone, the SDK's client doesn't step up.
`TestMixUp` and `TestImpersonatedMetadata` check the client refuses a forged `iss` and metadata that names another server.
