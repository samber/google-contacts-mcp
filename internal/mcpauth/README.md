# mcpauth

Shared OAuth 2.1 authorization server for remote MCP servers. Imports only the standard library and third-party modules; no other package of the host module.

Spec: [`docs/superpowers/specs/2026-12-02-shared-mcp-auth-design.md`](../../docs/superpowers/specs/2026-12-02-shared-mcp-auth-design.md).

## The standard

- Clients: CIMD (`https` client id URL) or DCR (`POST /oauth/register`, opt-in); public (`none`) or `private_key_jwt`.
- PKCE S256 on every code; exact redirect URI match apart from the host's case and the loopback port.
- Redirect URIs (DCR, CIMD documents, authorization requests): `https`; `http` on a loopback host; private-use schemes with or without a dot, except `javascript`, `data`, `file`, `vbscript`, `blob`, `about`, `ms-msdt` and `search-ms`; no userinfo, fragment or non-ASCII host.
- Errors before the redirect URI is verified show a page and never redirect (RFC 9700 4.11.2); after it, they redirect with `error`, `state` and `iss` (RFC 9207).
- Authorization requests: `state` at most 512 bytes, other parameters at most 4 KiB, no repeats (`resource` up to 4), checked before anything is stored.
- A wrong `resource` answers `invalid_target`; no `resource` still yields the `/mcp` audience.
- Unknown scopes are ignored, never refused; the product scope is granted and reported in the token response.
- Client keys: RSA 2048-4096, EC P-256, at most 20.
- Client assertions: at most 8 KiB, `sub` equal to `client_id`, `iat` and `nbf` not in the future, `exp` at most 1 h ahead, `aud` the token endpoint URL or the issuer (exact), each `jti` once per client; checked before fosite. A public client sending an assertion or a secret is refused.
- Fetches (CIMD, `jwks_uri`): SSRF guard, bounded size and time, cached, stale only on outage.
- Refresh tokens rotate on every use; reuse revokes the family.
- Logs carry error classes only above `debug`.
- Metadata lists revocation signing algorithms whenever `private_key_jwt` is listed.

## Upstream sign-in

- `Config.CallbackPath` (under `/oauth/`) is the upstream callback; the sign-in is bound to the browser by a cookie on `/oauth`.
- `Upstream.Start` redirects to the provider with `Pending.ID` as state; `Upstream.Finish` handles the callback and returns the user id, or an app step.
- An app step keeps the sign-in, with `Pending.SetAppData`, for 10 minutes in all. `Server.Resume` takes it once, hands its app data to the app's `finish`, and issues the code for the user id `finish` returns; an error from `finish` ends the sign-in.
- The app's step form carries `Pending.ID` and posts to a route under `/oauth/`, where the browser binding cookie is sent.
- `Server.BeginSignIn` starts a sign-in of the app's own kind; its callback goes to `Finish` and never yields a code.
- The upstream's `error` value is logged as an RFC 6749 code or `other`, never as sent.

## Conformance

`conformance.Run(t, factory)` runs the behavioral suite against the app's own wiring.
