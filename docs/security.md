# Security notes

Each instance is its own OAuth 2.1 authorization server toward MCP clients, built on the shared package `internal/mcpauth`. Its [README](../internal/mcpauth/README.md) is the reference for the rules of the first 3 sections; this page sums them up and adds what is specific to this server.

## Accepted clients

- Clients identify with a Client ID Metadata Document (an `https` client id URL the server fetches) or, with `--enable-dcr` (on by default), through Dynamic Client Registration at `/oauth/register`. ChatGPT's client, for one, is `https://chatgpt.com/oauth/client.json`, with `private_key_jwt`.
- A client is public (PKCE only) or authenticates with `private_key_jwt`, its keys inline (`jwks`) or at a `jwks_uri` on any `https` host. Registrations asking for a client secret are refused.
- Redirect URIs: `https` on any host, `http` on `localhost`, `127.0.0.1` and `::1` with any port, and private-use schemes (`cursor://...`), except `javascript`, `data`, `file`, `vbscript`, `blob`, `about`, `ms-msdt` and `search-ms`. Hosts must be ASCII, with no userinfo and no fragment. Registered and fetched clients may list at most 10 redirect URIs of 2 KiB each and a name of 100 characters.
- A request without `scope` gets the `contacts` scope; unknown scopes are ignored. A request without `resource` still gets a token for `<base-url>/mcp`.
- Clients unused for 180 days, or never used within 24 hours of registering, are purged daily, unless they still hold a live token. A client is used when it gets an authorization code or a refresh token.

## Security floor

- PKCE with S256 on every authorization code; the redirect URI must match a registered one exactly, apart from the host's case and the loopback port.
- The sign-in start (`/oauth/authorize`) refuses, before storing anything, a repeated parameter (`resource` may appear up to 4 times), a `state` over 2 KiB and any other parameter over 4 KiB. Errors before the redirect URI is verified show a page and never redirect.
- Tokens are bound to the `/mcp` resource (RFC 8707): a wrong `resource` answers `invalid_target`. Every authorization response carries the issuer (RFC 9207).
- Client keys: RSA 2048 to 4096 bits or EC P-256, at most 20. Client assertions: at most 8 KiB, `sub` equal to `client_id`, at most 1 hour of lifetime, `aud` the token endpoint or the issuer, each `jti` accepted once per client (stored as a hash). A public client sending an assertion or a secret is refused.
- Client metadata documents and key sets are fetched over HTTPS from public addresses only (SSRF guard), with a 5-second timeout and a 64 KiB cap. A document must come from its client id URL itself: a redirect refuses it. A key set may follow at most 3 redirects, each to `https` and checked the same way. A cached document is served at most 7 days past its expiry while its host is down. It is dropped as soon as the host answers 404, 410 or 400, answers with a redirect, answers 200 with a document this server refuses, or resolves to an address that is not public; the client's tokens then fail until its document is valid again, and work again without a new sign-in.
- The consent page shows the client's name and, in its own box, the host it will redirect you to, so a malicious client cannot pass itself off as Claude without you seeing where you will land. Pages carry no script, cannot be framed, and send no referrer.
- The consent form and Google's callback are bound to the browser that started the sign-in by a random value in the `__Host-mcpauth_csrf` cookie: `HttpOnly`, `Secure` and `SameSite=Lax`. Its `__Host-` prefix makes browsers accept it from the base host alone, so no other host of the same domain can set it. A sign-in in progress expires after 10 minutes.
- Endpoints open to anyone (client registration, client metadata fetch, sign-in start) are rate-limited (see "Rate limits") and cap their request bodies at 64 KiB, so a flood cannot fill the database.
- The HTTP server bounds header reads (10 s), the read of a whole request with its body (30 s) and idle connections (120 s).

## Tokens and refresh

- Issued tokens are opaque; the database stores only their signatures, keyed with secrets derived from the encryption keys. Tokens signed before a key rotation keep working while the old key stays listed. Access tokens last 1 hour. Unused refresh tokens expire after 180 days.
- An authorization code works once: a second exchange answers `invalid_grant` and revokes the tokens the first one issued.
- Refresh tokens rotate on every use. A refresh token presented again within 30 seconds of its first use (an assistant retrying after a lost answer) gets a new pair and retires the pair the first use issued. Past those 30 seconds, or after a revocation, reusing a refresh token revokes the whole family: the user signs in again.
- `/oauth/revoke` (RFC 7009) revokes the whole grant from either token.

## Google sign-in

- The server signs users in with Google using PKCE with S256 and an OpenID Connect nonce.
- It checks the ID token's signature, issuer, audience, expiry and nonce, and requires a verified e-mail. A grant without the contacts permission or without a refresh token is refused.
- `--allowed-domains`, when set, limits who may sign in. A Workspace account is matched by its `hd` claim. A bare e-mail domain counts only for `gmail.com` and `googlemail.com`: anyone can create a Google account on any other address.
- A Google account seen for the first time is signed up, a known one is signed in. A new consent always replaces the stored Google tokens.
- Refusal pages ("Google sign-in failed", "E-mail not verified", "Permission missing on Google", "Account not allowed", "Something went wrong") use the authorization server's layout. A refused sign-in stores no Google token. One refused after Google's code exchange does not revoke the new Google grant: it stays until the user removes the app in their Google account.

## Google tokens

- Google access and refresh tokens are encrypted with AES-256-GCM under a rotatable keyring, bound to the user they belong to (the user id is the additional data). A copy of the database alone does not reveal them. Keys rotate with `genkey` and `rekey`.
- Secrets are read from the environment only, never from flags: `ENCRYPTION_KEYS` and `GOOGLE_CLIENT_SECRET`. Printed or logged, the configuration types show `[redacted]` in place of these secrets and of the metrics password.
- Each user has at most 1 refresh in flight in the process. A refresh changes the stored row only while it still holds the refresh token it used, so a new consent that lands mid-refresh is never overwritten.
- When Google answers `invalid_grant` to a refresh (grant revoked or expired), the server deletes the user, unless a new consent replaced the grant meanwhile. The assistant then starts a new sign-in.
- The server never forwards a token it issued to Google.

## Hosts and redirects

- Google calls go to fixed Google endpoints set in code: the People API at `people.googleapis.com`, Google's OAuth endpoints and its ID token keys. No flag changes them.
- Each People API and token request is bounded to 30 seconds, a fetch of Google's ID token keys to 10 seconds.
- The Google HTTP clients (People API, token, revocation and ID token keys) never follow redirects, so a hostile answer cannot move a bearer token or the client secret to another host.

## Rate limits

- Each user has a read bucket (120 a minute by default, `--rate-limit-reads`) and a write bucket (30 a minute, `--rate-limit-writes`), each with a burst of a sixth of its rate, in memory. A user's writes run 1 at a time. A refused call says when to retry.
- The MCP endpoint takes one JSON-RPC request per HTTP call and refuses a batch (a JSON array body) with a 400, so one request cannot run many calls past the in-flight cap. A request body is capped at 1 MiB (413 above it).
- `--max-in-flight-requests` (1000) caps the MCP requests running at once. Long-lived `subscriptions/listen` streams count in it, so they have their own bounds: `--max-in-flight-streams` (100) across all users, 5 per account, and `--max-stream-lifetime` (1 hour) after which a stream is ended and the client reconnects. A refused stream gets a JSON-RPC error; one account cannot fill the instance's request slots.
- The authorization server's budgets are global and fixed: 5 client registrations a second (burst 20), 20 new sign-ins a second (burst 100), and 5 outbound fetches a second (burst 20) each for client metadata documents and key sets. A spent budget refuses the request: registration answers 429 with `Retry-After`, a sign-in start the "Too many sign-ins" page (also 429).

## Tools

- Tools pass Google only `people/c<digits>` contact names and `contactGroups/<id>` group names, so no argument can reach another People API resource. A group named by its label is first looked up in the user's own groups.
- Write tools change your real address book, and their descriptions say so. Clients see `delete_contacts` and `delete_contact_group` flagged as destructive and the read tools flagged as read-only.

## Logs and metrics

- Logs never contain tokens, codes, secrets, contact data or Google response bodies at the default level. Each tool call logs 1 info line with tool, user id, user label (the e-mail address of the Google account), duration, status, Google status and result count. A call that fails in the server or at Google also logs its cause, with no argument or result. Error details that could quote a client's metadata document or assertion are logged at `debug` only. Every failure returned to a client is logged with its error class and, for a Google status or kind, that status or kind, never the text of the error: a failed call on its tool call line, a failed item of a batch or part of an answer on its own `tool item failed` line (with the item index or part name), and every HTTP answer with a status of 400 or more on a `http response failed` line (method, route without query string, status, and the OAuth or JSON-RPC error code of a JSON answer).
- `debug` also logs tool arguments and results: do not use it in production. The server warns at start when the level is `debug`.
- Metrics are off by default. They carry no user or client identifiers and sit behind basic authentication (a password of at least 16 characters).

## Data stored

- The database holds, per user, the Google account id (`sub`), the e-mail address, the creation and last-use times, and the encrypted Google tokens.
- The authorization server adds its rows: clients, signatures of issued tokens, hashes of client assertion ids, and sign-ins in progress. A sign-in in progress holds the PKCE verifier and the nonce sent to Google, unencrypted, for at most 10 minutes: the verifier is useless without the code Google sends only to the user's browser.
- Contact data never touches disk: contacts, groups, tool arguments and results pass through memory only.

## Disconnection and erasure

- `google-contacts-mcp disconnect <email|google-sub>` revokes the user's Google grant, then deletes the user. A failed revoke only warns: the local data goes regardless, and the user can still remove the app in their Google account.
- Users inactive for 180 days are purged daily: their rows are deleted first, then the Google grant is revoked. A user who used the server or reconnected in the meantime is kept.
- Deleting a user, by any path (`disconnect`, the purge, Google refusing a refresh), removes every row about them in 1 transaction: the user row, the Google tokens and the tokens issued to their assistants. Nothing about them stays in the database.

## Website

- The website is static and served apart from the Go server. Its production builds load Google Tag Manager (container `GTM-TQ9RT3C6`), PostHog (through a first-party proxy host, no session recording) and Ahrefs Web Analytics. They start after the window load event, once the browser is idle; no analytics tag has a `noscript` fallback.
- The site's own events carry a name and nothing else (`connector_url_copy`, `github_click`).
- The Go server serves no page of its own and loads no third-party script; its authorization pages are drawn from the website's design files.

Please report vulnerabilities privately through the repository's **Security** tab, not in a public issue.
