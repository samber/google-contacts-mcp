# mcpauth

Shared OAuth 2.1 authorization server for remote MCP servers. Imports only the standard library and third-party modules; no other package of the host module.

Spec: [`docs/superpowers/specs/2026-12-02-shared-mcp-auth-design.md`](../../docs/superpowers/specs/2026-12-02-shared-mcp-auth-design.md).

## The standard

- Clients: CIMD (`https` client id URL) or DCR (`POST /oauth/register`, opt-in); public (`none`) or `private_key_jwt`.
- PKCE S256 on every code; exact redirect URI match apart from the loopback port.
- Authorization requests: `state` at most 512 bytes, other parameters at most 4 KiB, no repeats (`resource` up to 4), checked before anything is stored.
- A wrong `resource` answers `invalid_target`; no `resource` still yields the `/mcp` audience.
- Unknown scopes are ignored; the product scope is granted.
- Client keys: RSA 2048-4096, EC P-256, at most 20.
- Client assertions: at most 8 KiB, `sub` equal to `client_id`, `iat` and `nbf` not in the future, `exp` at most 1 h ahead, `aud` the token endpoint URL or the issuer (exact), each `jti` once per client; checked before fosite. A public client sending an assertion or a secret is refused.
- Fetches (CIMD, `jwks_uri`): SSRF guard, bounded size and time, cached, stale only on outage.
- Refresh tokens rotate on every use; reuse revokes the family.
- Logs carry error classes only above `debug`.
- Metadata lists revocation signing algorithms whenever `private_key_jwt` is listed.

## Conformance

`conformance.Run(t, factory)` runs the behavioral suite against the app's own wiring.
