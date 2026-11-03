# MCP authorization, an MCP gateway, and an agent service with OpenID Connect

An MCP server that only answers requests carrying an access token issued for it, and an MCP client that gets one, following the MCP authorization specification of 2026-07-28: Protected Resource Metadata (RFC 9728), PKCE with S256, the `resource` parameter (RFC 8707), the `iss` check on the authorization response (RFC 9207), Client ID Metadata Documents, and step-up when a tool needs a scope the token lacks.
The MCP transport and the client's authorization flow come from the official MCP Go SDK; token verification and per-tool scopes are the code here, since the SDK leaves the first to the server and does the second for a whole endpoint only.

The `gateway` package builds on it: one MCP server that agents connect to, in front of the servers that do the work, which decides every tool call against a policy, publishes only tools an operator approved, trades the agent's token for a narrow one per upstream (RFC 8693 token exchange), keeps a tamper-evident audit log, and can revoke a user, an agent, or a tool at once.

The `agentweb` package is an agent service people use from a browser: it signs them in with OpenID Connect (authorization code with PKCE, state, and nonce), keeps every token on the server behind a session cookie (the backend-for-frontend pattern of RFC 10017), lets them connect accounts at other services, stores those credentials encrypted and bound to each user, refreshes them one at a time as they expire, and revokes them on disconnect (RFC 7009).

It is its own module, so the book's main module stays free of dependencies.

| Path | What it holds |
| --- | --- |
| `resource/` | The resource server's side. `Verifier` checks a JWT access token (RFC 9068): ES256 only, `typ` `at+jwt`, issuer, audience, expiry, and a key fetched again when a new key ID appears. `ToolScopes` checks each `tools/call` against the scopes its tool needs and answers with the `insufficient_scope` challenge a client steps up from. `NewServer` puts an MCP server behind both, with its Protected Resource Metadata. |
| `servers/` | The servers the examples protect: two issue tracker tools, a refunds service, and a calendar API |
| `gateway/` | The MCP gateway: `Policy`, `Approve` and `Pin`, `Broker`, the audit `Log`, and `Gateway` with its admin API |
| `agentweb/` | The agent service: sign-in and sessions, connecting accounts, the encrypted `Vault`, `TokenFor`, and a tool that uses it |
| `client.go` | `NewOAuthHandler`, `ClientMetadata`, and `LoopbackFetcher`: the client's side |
| `authserver/` | A small authorization server for tests and the demos: OpenID Connect, confidential clients, rotating refresh tokens with reuse detection, revocation, and token exchange; not for production |
| `main.go`, `demo.go` | The MCP authorization demo, which prints every HTTP request of the flow |
| `cmd/gateway/` | The gateway demo |
| `cmd/agentweb/` | The agent service demo |

## Run it

From this directory, with no API key and no network beyond the local machine:

```console
$ go run .
```

The output is in `testdata/demo.txt`: discovery, authorization with PKCE and the resource parameter, a search with `issues:read`, a step-up to `issues:write` to file an issue, and the token refused at a second MCP server because its audience is the first.

```console
$ go run ./cmd/gateway
```

The output is in `cmd/gateway/testdata/gateway.txt`: two agents shown different tools, a denied call that reaches nothing, a refund made with an exchanged token, the agent's own token refused by the upstream, a tool quarantined when its definition changes, an agent revoked, and the audit log, verified and then tampered with.

```console
$ go run ./cmd/agentweb
```

The output is in `cmd/agentweb/testdata/agentweb.txt`: a sign-in, a calendar connected, a question answered with the user's own token, two questions after it expires sharing one refresh, another user who can't reach the first one's calendar, a stolen refresh token refused without the client secret and, with it, setting off reuse detection, and a sign-out that ends the session on the server.

## Test it

```console
$ go test -race ./...
```

`TestVerifyRefuses` covers the tokens a server must refuse: for another resource, from another issuer, expired, without an expiry, an ID token, `alg` `none`, HS256 keyed with the public key, and signed by another key.
`TestStepUp` shows why `ToolScopes` exists: with the SDK's middleware alone, the SDK's client doesn't step up.
`TestMixUp` and `TestImpersonatedMetadata` check the client refuses a forged `iss` and metadata that names another server.
In `agentweb/`, the tests cover a sign-in answer that doesn't belong to the browser (no login cookie, a changed state, another issuer, another sign-in's code, a changed nonce), the session cookie's attributes, cross-site POSTs, a credential row copied to another user, many tool calls sharing one refresh, a refresh that outlives its caller, and revocation on disconnect.
In `gateway/`, the tests cover a denied call never reaching an upstream, the filtered tool list, the exchanged token, a changed tool quarantined, a revocation cancelling a call in flight, the admin API's scope, and tampering with the audit log.
