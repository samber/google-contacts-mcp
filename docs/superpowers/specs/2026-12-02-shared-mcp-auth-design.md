# Shared MCP authorization package: design

Status: approved by the owner on 2026-12-02.

## Intent

Three remote MCP servers (google-contacts-mcp "GC", trakt-mcp "TR", car-mcp/tesla "TS") each run their own OAuth 2.1 authorization server for MCP clients. They were built by copy-and-adapt and drifted: the same feature (`private_key_jwt`) landed three times in three shapes within days, and an audit found 26 auth differences. The owner wants one standard, written once, that every server follows.

The yardstick is compatibility: any agent must be able to connect, from hosted assistants (Claude, ChatGPT, Gemini) and coding CLIs (Claude Code, Codex, Gemini CLI) to agents built with any framework that implements OAuth.

## Goals

- One authorization package, byte-identical in the three repositories.
- Lenient toward every request shape a real OAuth client sends; strict on every check that protects users (the security floor below).
- A conformance test suite that encodes the standard, written before the code moves.
- A local edit to a copy fails the build, so copies cannot drift silently.

## Non-goals

- Personal access tokens or any non-OAuth way in (agents that only send a fixed header stay out).
- Device authorization grant (RFC 8628).
- Confidential DCR clients authenticating with a client secret (`client_secret_basic`, `client_secret_post`): refused.
- A shared public Go module or a new repository: the code is copied, not imported.
- OpenID Connect provider features, multi-instance deployments.

## Anti-goals

- An agent that connects today fails afterwards (beyond the one-time reconnect at the switch).
- Any rule of the security floor relaxed for compatibility.
- A copy edited in place and diverging from the canonical one.
- Client documents, assertions, tokens or codes written to logs above `debug`.

## Constraints

- Go 1.26, `CGO_ENABLED=0`, ory/fosite v0.49, go-jose v3, modernc SQLite with DELETE journal mode, exactly one process per server.
- GC and TR are MIT open source; TS (car-mcp) is proprietary. The package is MIT and its copy in car-mcp keeps the MIT notice (a `LICENSE` file inside the package directory).
- The servers keep their current public URLs: `/oauth/authorize`, `/oauth/token`, `/oauth/revoke`, `/oauth/register`, `/.well-known/oauth-authorization-server`, `/.well-known/oauth-protected-resource[/mcp]`, and each upstream callback path.

## Approaches considered

1. **Shared spec document only**, kept identical by a CI copy check. Cheapest; nothing checks code against the text, so drift continues. Rejected.
2. **Spec plus a shared conformance suite**, code stays per repo. Drift becomes a red build, but every fix is still written three times. Kept as step 1 of the chosen approach.
3. **Shared package, suite first** (chosen). One implementation of the standard, with the suite as its tests. The owner first chose a public module, then chose to copy the code into each repository instead of importing it: no cross-repo release, each repository stays self-contained, and a hash check replaces the import as the guard against divergence.

## The standard

### Accepted (lenient)

- Client identification by CIMD (`https` client id URL) or by DCR (`POST /oauth/register`, on by default with `--enable-dcr`).
- DCR clients: public (`none`) or `private_key_jwt` with an inline `jwks` or a `jwks_uri`; the key set is validated and stored normalized. Requests for a client secret are refused with `invalid_client_metadata`.
- CIMD documents: inline `jwks` or `jwks_uri`; the auth method is the singular `token_endpoint_auth_method` when it is supported and listed in `token_endpoint_auth_methods_supported`, otherwise the list decides, `none` before `private_key_jwt`.
- A `none` document that declares keys: keys dropped, client accepted.
- `token_endpoint_auth_signing_alg` optional: the assertion header `alg` is used when it is in the allow-list (RS256, PS256, ES256).
- Assertion `aud`: the token endpoint URL or the issuer, exact match.
- Redirect URIs: `https` on any host; `http` on `127.0.0.1`, `localhost` and `::1` with any port (RFC 8252); private-use schemes with or without a dot, except `javascript`, `data`, `file`, `vbscript`, `blob` and `about`; non-ASCII hosts refused.
- No `scope` parameter: the product's scope is granted. Scopes the server does not know (`openid`, `offline_access`, another product's scope) are ignored, never refused; the token response's `scope` reports what was granted (RFC 6749 §3.3). No `resource` parameter: the token still gets the `<base-url>/mcp` audience.
- `jwks_uri` on any `https` host (no same-host rule), behind the SSRF guard.

### Security floor (strict)

- PKCE S256 on every authorization code; exact redirect URI match apart from the loopback port. A code is exchanged once: a second exchange answers `invalid_grant` and revokes the tokens the first one issued (RFC 6749 §4.1.2).
- Authorization requests: `state` at most 512 bytes, other parameters at most 4 KiB, repeated parameters refused (`resource` may repeat up to 4 times), all checked before anything is stored.
- Redirect URIs whose host is not ASCII are refused.
- A wrong `resource` answers `invalid_target`, at the authorization endpoint and at the token endpoint (code exchange and refresh). A refused token request consumes no code and rotates no refresh token.
- Client keys: RSA 2048 to 4096 bits, EC P-256 only, at most 20 keys; an empty `use` becomes `sig`, other uses are dropped, a set with no signature key is refused. A `kid` longer than 256 bytes refuses the set; kept keys lose their certificate fields (`x5c`, `x5u`, `x5t`, `x5t#S256`). An inline set (DCR `jwks`, CIMD document `jwks`) larger than 8 KiB once normalized is refused: DCR answers `invalid_client_metadata`, CIMD treats the document as invalid. A set fetched from `jwks_uri` lives in memory only, under the 64 KiB fetch limit.
- Client assertions: at most 8 KiB, `sub` equals `client_id`, `iat` and `nbf` not in the future, lifetime at most 1 hour (an expired or too long one answers `invalid_client`), each `jti` accepted once, stored as SHA-256 of `client_id` + NUL + `jti`. Checked before fosite.
- A public client sending an assertion or a secret is refused.
- CIMD fetch: SSRF guard, 5 s timeout, 64 KiB cap, cached up to 24 h, served stale up to 7 days on an outage only. A 404, 410 or 400, or a 200 with an invalid document, drops the cached document only: tokens already issued to that client stay, but every use re-resolves the client, so they fail while the document is refused and work again on their own once it is valid. A definitive refusal (404, 410, 400, an invalid 200, a host on a forbidden address) is remembered in memory for 1 minute, at most 4096 refusals (when full, expired ones are dropped first, else nothing new is kept): within that minute a use of the client answers the same refusal without fetching, without spending the fetch budget and without counting it again in `DocumentRefused`, so a fixed document is read again at most a minute later. Network failures, timeouts, 5xx and a spent budget are never remembered. One bad fetch of a large assistant's document must never log out all its users.
- Key-set fetch: same SSRF guard; cached 5 min to 24 h following `Cache-Control`; served stale up to 24 h on transient errors only; 404, 410, 400, a refused 200 or a forbidden address drops it; a refetch forced by an unknown `kid` at most once a minute per URL; cache capped at 1000 entries.
- Refresh tokens rotate on every use. A refresh token presented again within 30 s of its first rotation gets a new pair, and every other token of its family is revoked: only the latest pair lives, and the window never extends. The window end is stored in whole seconds, so the window lasts 29 to 30 s. Past 30 s, after a revocation, or for a token revoked as another token of its family, reuse revokes the family.
- A code or refresh token that fails verification (signed under a removed secret, or forged) answers `invalid_grant` (RFC 6749 §5.2): MCP clients start a new sign-in on `invalid_grant`. One exception: a refresh token carrying a stored token's signature after a key part that is not base64url answers `invalid_request`, because fosite returns the decoding error itself, not one of its token errors; only a tampered token takes that shape.
- Logs carry error classes only above `debug`; the upstream callback `error` value is sanitized.
- Authorization server metadata lists `revocation_endpoint_auth_signing_alg_values_supported` whenever `private_key_jwt` is listed (RFC 8414).

## Package and app boundary

The package lives at `internal/mcpauth/` (subpackages left to the builder). It provides:

- Discovery: authorization server metadata, protected resource metadata on both paths, `WWW-Authenticate` with `resource_metadata` on 401.
- Clients: CIMD fetcher and resolver, DCR, client authentication, key-set fetcher.
- Authorization: the size caps, redirect rules, PKCE, CSRF cookie, pending sign-ins, RFC 9207 `iss`, consent page.
- Consent and error pages: one set of templates styled from each product's landing page (see "Consent and error pages" below).
- Tokens: token and revoke endpoints, refresh rotation, the `/mcp` audience, the bearer verifier and user id lookup used on `/mcp`.
- Storage: its own tables, prefixed `auth_`, created by its own migrations on the app's `*sql.DB`; expired-row cleanup; a call that deletes every auth row of one user; for app dashboards, a list of one user's clients with first and last use, and a call that revokes one user's tokens for one client.
- Observability: structured logs with error classes; metrics registered under the app's namespace (client auth results, key-set fetches, refused documents).

Each app supplies a small interface:

- Upstream sign-in: start (redirect to Google, Trakt or Tesla) and finish (callback). Finish returns either the app's user id, or an app step to run before the code is issued (for example a form shown after the upstream callback). The package keeps the pending sign-in open, stores the app's data in it, and lets the app resume it with the user id once the step is done.
- Non-MCP sign-ins through the same upstream callback: pending sign-ins carry a kind, and a sign-in that is not for an MCP client (TS's website sign-in at `/web/login`) is handed back to the app at the callback. Tesla keeps one registered redirect URI.
- Product config: scope string, branding, refresh token lifetime (180 days for GC and TR, 90 days for TS, Tesla's grant lifetime).
- Hooks: user deleted, metrics recorder.

TS keeps outside the package: the dashboard API, web sessions and `/web/login`, multi-host routing, billing.

## Consent and error pages

The consent page is the one screen every user sees while connecting an assistant. It must be beautiful and read as part of the product's website, not as a generic OAuth screen.

- **Design source: the landing page.** Each app passes its site's own design files, so the pages share its look exactly:
  - `site/src/styles/tokens.css` (colours, light and dark, type scale, spacing, radii), embedded byte-identical; a test fails when it differs from the site's file, like the plugin icon test.
  - The site's text font (Schibsted Grotesk, latin woff2 from `@fontsource-variable/schibsted-grotesk`), embedded and served by the authorization server itself, so the page makes no third-party request.
  - The site's `favicon.svg` as the logo; header and footer that mirror `Header.astro` and `Footer.astro` (logo, product name, links to the privacy policy and terms on `--site-url`).
- **Layout:** one centered card on the site's background; the client's name and host shown prominently (the host is what lets a user spot an impostor); the scope as one plain sentence from the app; Allow and Deny in the site's button styles; light and dark from the tokens; built for a phone first.
- **The same layout serves** the error page, and is exposed to the app for its own pages in the sign-in flow (TS's e-mail step).
- **Page security:** `Content-Security-Policy` with `default-src 'none'`, styles, fonts and images from the server only, `frame-ancestors 'none'` (the consent page must never be framed); no script. No `form-action`: Chrome applies it to the redirects that follow a form, and the consent form's answer redirects to the upstream and to the client (any host, private-use schemes).
- **Approval:** before the first switch, screenshots of the consent and error pages (phone and desktop, light and dark) for each product go to the owner next to the landing page; rollout waits for that approval.

## Storage and switchover

- The package's migrations share the app's `schema_migrations` table, with names namespaced as `mcpauth/NNN_*.sql`, so each app's unknown-migration guard (`ErrUnknownMigration`) keeps working.
- At the switch, each app ships one migration of its own. It copies the DCR client registrations (public and `private_key_jwt`) into the package's client table, so an assistant that saved its `client_id` keeps working without re-registering, then drops the old auth tables: tokens, pending authorizations, assertion `jti` rows and the CIMD document cache (documents are refetched). Upstream data stays: users and their Google, Trakt or Tesla tokens.
- Every user re-authorizes their assistant once; nobody has to remove and re-add a connector. Release notes and each README say so.
- Each app's user deletion list (`deleteUserChildren` or equivalent) calls the package's delete-user function.

## Copies and the edit guard

- GC holds the canonical copy. Changes are made there only.
- The package tree is copied by hand into a target checkout of TR or car-mcp (`tesla/internal/mcpauth/`), rewriting only the import path prefix. The procedure is written once in GC's CLAUDE.md, "Shared package rule".
- Each copy holds a `SOURCE` file: the canonical commit and a hash of the package's files with the import prefix normalized. A test inside the package recomputes the hash and fails on mismatch, so `make test` catches a local edit in any repository.
- CLAUDE.md in each repository states the rule, and the jargon block on CIMD, DCR, `private_key_jwt` and PKCE becomes one text that points to the package README.

## Conformance suite

- Lives inside the package and is copied with it. It runs black-box HTTP tests against a server built by a factory the app passes in, with a fake upstream sign-in.
- It covers every rule of "The standard": each lenient case accepted, each floor case refused, plus discovery documents and the full code and refresh flow for a public client, a CIMD `private_key_jwt` client and a DCR `private_key_jwt` client.
- Step 1 writes the suite before code moves. Run against today's three servers (not committed), its failures are the list of behaviour changes each server gets at its switch.

## Rollout

1. Suite and package in GC, test-first; GC switches to the package (one pull request).
2. TR switches (one pull request: copied package, upstream adapter, drop migration).
3. TS switches (one pull request; TS's extras stay outside the package).

Each switch updates the repository's `docs/security.md` and CLAUDE.md.

The owner's drift audit of 2026-12-01 (kept outside the repositories) tracks the differences this design closes: key checks, redirect hosts, key-set caching, assertion lifetime and replay keys, `jwks_uri` rules, pre-fosite assertion checks, `none` clients with keys, assertion `aud`, metadata fields, callback error logging, fetcher wiring, refetch throttling, cache bounds, inline `jwks`, auth method choice, signing algorithm, DCR with `private_key_jwt`, missing scope, client record shape, the replay table, auth metrics, auth test coverage, and the auth wording in CLAUDE.md and `docs/security.md`. The authorization caps, key `use` handling, refused-document handling and unknown-client logging were already aligned before this design.

Differences that stay per app, by design: scope string, branding, refresh token lifetime, upstream sign-in, and TS's dashboard, web sessions, multi-host routing and billing.

## Left to the builder

- File and subpackage layout inside `internal/mcpauth/`, exact interface signatures.
- Exact SQL of the `auth_` tables and of each drop migration.
- Metric names, under each app's namespace.
- How the consent template receives branding (struct fields, embedded assets).
- The hashing scheme of the edit guard, as long as it normalizes the import prefix and fails `make test` on any edit.
