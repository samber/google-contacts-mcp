# Security notes

Each instance is its own OAuth 2.1 authorization server toward MCP clients, built on the shared package `internal/mcpauth`. Its [README](../internal/mcpauth/README.md) is the reference for every rule below; this page sums them up and adds what is specific to this server.

## Accepted clients

- Clients identify with a Client ID Metadata Document (an `https` client id URL the server fetches) or, with `--enable-dcr` (on by default), through Dynamic Client Registration at `/oauth/register`.
- A client is public (PKCE only) or authenticates with `private_key_jwt`, its keys inline (`jwks`) or at a `jwks_uri` on any `https` host. Registrations asking for a client secret are refused.
- Redirect URIs: `https` on any host, `http` on `localhost`, `127.0.0.1` and `::1` with any port, and private-use schemes (`cursor://...`), except `javascript`, `data`, `file`, `vbscript`, `blob`, `about`, `ms-msdt` and `search-ms`. Hosts must be ASCII. Registered and fetched clients may list at most 10 redirect URIs of 2 KiB each and a name of 100 characters.
- A request without `scope` gets the `contacts` scope; unknown scopes are ignored. A request without `resource` still gets a token for `<base-url>/mcp`.

## Security floor

- PKCE with S256 on every authorization code; the redirect URI must match a registered one exactly, apart from the host's case and the loopback port.
- The sign-in start (`/oauth/authorize`) refuses, before storing anything, a repeated parameter (`resource` may appear up to 4 times), a `state` over 512 bytes and any other parameter over 4 KiB. Errors before the redirect URI is verified show a page and never redirect.
- Tokens are bound to the `/mcp` resource (RFC 8707): a wrong `resource` answers `invalid_target`. Every authorization response carries the issuer (RFC 9207).
- Client keys: RSA 2048 to 4096 bits or EC P-256, at most 20. Client assertions: at most 8 KiB, `sub` equal to `client_id`, at most 1 hour of lifetime, `aud` the token endpoint or the issuer, each `jti` accepted once (stored as a hash). A public client sending an assertion or a secret is refused.
- Client metadata documents and key sets are fetched over HTTPS from public addresses only (SSRF guard), with a 5-second timeout and a 64 KiB cap. A key set fetch from a `jwks_uri` follows up to 3 redirects, to `https` URLs only, and the SSRF guard checks each one again. A client metadata document must come from its client id URL itself: an answer with a redirect is a refused document. A cached document is served at most 7 days past its expiry while its host is down. It is dropped as soon as the host answers 404, 410 or 400, answers with a redirect, answers 200 with a document this server refuses, or resolves to an address that is not public; the client's tokens then fail until its document is valid again, and work again without a new sign-in.
- The consent page shows the client's name and, in its own box, the host it will redirect you to, so a malicious client cannot pass itself off as Claude without you seeing where you will land. Pages carry no script, cannot be framed, and send no referrer.

## Tokens and refresh

- Issued tokens are opaque; the database stores only their signatures, keyed with secrets derived from the encryption keys. Tokens signed before a key rotation keep working while the old key stays listed. Access tokens last 1 hour. Unused refresh tokens expire after 180 days.
- Refresh tokens rotate on every use. A refresh token presented again within 30 seconds of its first use (an assistant retrying after a lost answer) gets a new pair and retires the pair the first use issued. Past those 30 seconds, or after a revocation, reusing a refresh token revokes the whole family: the user signs in again.
- `/oauth/revoke` (RFC 7009) revokes the whole grant from either token.

## Google sign-in

- The server signs users in with Google using PKCE and an OpenID Connect nonce. It checks the ID token's signature, issuer, audience, expiry, nonce and verified e-mail, requires the contacts permission, and applies `--allowed-domains`.
- Google tokens are encrypted with AES-256-GCM, bound to the user they belong to. Keys rotate with `genkey` and `rekey`.

## Tools and logs

- Tools accept only `people/c<digits>` contact names and `contactGroups/<id>` group names, so no argument can reach another People API resource.
- Write tools change your real address book. Clients see `delete_contact` and `delete_contact_group` flagged as destructive and the read tools flagged as read-only.
- Logs never contain tokens, codes, secrets or Google responses. Error details that could quote a client's metadata document or assertion are logged at the `debug` level only. Metrics carry no user or client identifiers and sit behind basic authentication.

Please report vulnerabilities privately through the repository's **Security** tab, not in a public issue.
