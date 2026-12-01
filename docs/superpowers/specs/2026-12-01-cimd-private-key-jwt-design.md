# CIMD clients with private_key_jwt

Date: 2026-12-01. Status: draft, awaiting approval.

## Intent

ChatGPT identifies itself with a Client ID Metadata Document (CIMD) that declares `token_endpoint_auth_method: private_key_jwt`. The server refuses it today, because it only serves public clients. PR #47 worked around this by switching the ChatGPT plugin to Dynamic Client Registration (DCR).

Goal: accept CIMD clients that authenticate with `private_key_jwt`, so the plugin and any manual ChatGPT install can use CIMD. Users still paste only the MCP URL.

## Goals

- A CIMD document may declare `none` or `private_key_jwt`. Both work side by side, chosen per client.
- For `private_key_jwt`, the server verifies the signed `client_assertion` at `/oauth/token` and `/oauth/revoke`.
- A replayed assertion (same `jti`) is refused.
- `plugin/openai/.mcp.json` goes back to `"mode": "cimd"`.
- DCR stays enabled by default. Public clients behave exactly as today.

## Non-goals

- `client_secret_basic`, `client_secret_post`, `client_secret_jwt`, `tls_client_auth`.
- Confidential DCR clients. DCR stays public-only.
- Removing or changing the default of `--enable-dcr`.

## Anti-goals

- Weakening the public-client path: a client declaring `none` must still be refused when it sends a `client_assertion`.
- Any new unauthenticated outbound fetch that bypasses the SSRF guard.
- A `private_key_jwt` client being treated as authenticated without a verified assertion.

## Constraints

- fosite v0.49.0 verifies `private_key_jwt` itself when the client implements `fosite.OpenIDConnectClient` and the store implements `ClientAssertionJWTValid` / `SetClientAssertionJWT`.
- fosite requires the assertion `alg` to equal the client's declared `token_endpoint_auth_signing_alg` exactly.
- fosite checks `aud` against `TokenURL` (`<base-url>/oauth/token`), `iss` and `sub` against the client id, `exp`, and a `jti`.
- fosite fetches a `jwks_uri` through `Config.HTTPClient`, not through our SSRF-guarded fetcher.
- Single SQLite file, one instance. Migrations are embedded.
- Never log assertions, keys or token request bodies.

## Approaches considered

1. Full verification (chosen). Store the client's keys or `jwks_uri` and algorithm; fosite verifies assertions; `jwks_uri` is fetched through a guarded HTTP client. Costs one migration and a `jti` table.
2. Inline `jwks` only. Smaller, no new fetch path, but fails if ChatGPT publishes a `jwks_uri`.
3. Accept the declaration and ignore the assertion, relying on PKCE. Smallest, but the document claims an authentication the server never enforces. Rejected.

## Design

### CIMD document (`internal/oauth/cimd.go`)

- Read three more fields: `token_endpoint_auth_signing_alg`, `jwks_uri`, `jwks`.
- `token_endpoint_auth_method` accepts `none` (default) or `private_key_jwt`. Any other value is refused as today.
- For `private_key_jwt`:
  - exactly one of `jwks` and `jwks_uri` is present;
  - `token_endpoint_auth_signing_alg` is in an allow-list of asymmetric algorithms: `RS256`, `PS256`, `ES256`. `HS*` and `none` are refused;
  - `jwks_uri` is an `https` URL with the same checks as `client_id` (no userinfo, no fragment);
  - inline `jwks` is bounded (document size cap already applies, plus a maximum key count), holds public keys only (a key carrying private members is refused), and each key type matches the algorithm family.
- For `none`: `jwks`, `jwks_uri` and a signing alg are ignored, not stored.

### Storage (`internal/store`)

- The auth method, signing algorithm, `jwks` and `jwks_uri` travel in the existing `oauth_clients.metadata` JSON. No column change. Existing rows read as `none`.
- New migration adds a table of seen assertion ids: `jti` primary key, `expires_at`.
- `SetClientAssertionJWT` refuses an `exp` more than one hour ahead, so a signed assertion cannot pin a row indefinitely.
- `ClientAssertionJWTValid` returns an error when the `jti` exists and has not expired. `SetClientAssertionJWT` inserts and fails on a duplicate, so two concurrent uses of one assertion cannot both succeed.
- The hourly cleanup job deletes expired `jti` rows.
- `OAuthClient` implements `fosite.OpenIDConnectClient`. `IsPublic()` is `false` only when `auth_method` is `private_key_jwt`.

### fosite wiring (`internal/oauth/provider.go`)

- Set `Config.HTTPClient` to a client built on the CIMD fetcher's guarded transport: no proxy, public addresses only, short timeout, no retries, response size cap.
- Keep `TokenURL` as is. Document that clients set `aud` to `<base-url>/oauth/token`.
- Failures during assertion verification are logged at `info` with the fosite error code and hint, never the assertion.

### Metadata (`internal/oauth/metadata.go`)

- `token_endpoint_auth_methods_supported` and `revocation_endpoint_auth_methods_supported` list `none` and `private_key_jwt`.
- Add `token_endpoint_auth_signing_alg_values_supported` with the allow-list.

### Plugin and docs

- `plugin/openai/.mcp.json`: `"mode": "cimd"`. Bump `version` in `plugin.json` (OpenAI rejects a changed package with an old version).
- Update `CLAUDE.md` (jargon, package map), `docs/self-hosting.md` and `docs/directory-submission.md`.

## Behaviour matrix

| Client declares | Sends `client_assertion` | Result |
| --- | --- | --- |
| `none` (CIMD or DCR) | no | accepted, PKCE only (unchanged) |
| `none` | yes | refused |
| `private_key_jwt` | valid, fresh `jti` | accepted |
| `private_key_jwt` | missing | refused |
| `private_key_jwt` | wrong key, wrong `alg`, wrong `aud`, expired, or reused `jti` | refused |

## Tests

- Table tests for every row of the matrix, plus `alg: none`, `HS256`, and a key of the wrong type.
- Replay: same assertion twice, sequentially and concurrently.
- Pivot values: `exp` in the past and exactly now, missing `jti`, empty `jwks`, `jwks` with a private member, oversized `jwks`, `jwks_uri` resolving to a private address, `jwks_uri` slow or returning 5xx or malformed JSON.
- Refresh grant and revocation for a `private_key_jwt` client.
- Mutation checks on the critical paths: remove the `jti` check, remove the `alg` allow-list, make `IsPublic` always `true`. Each must break a test.
- Gates: `gofmt -l .`, `go vet ./...`, `make lint`, `make test`, then `make plugin-openai`.

## Open items

- ChatGPT's real CIMD document is not yet read. It decides whether it uses `jwks` or `jwks_uri`, and whether it sets `token_endpoint_auth_signing_alg`. Because fosite needs an exact algorithm, the default when the field is absent (builder's call: refuse, or assume `RS256`) is settled once the document is seen.
- Key rotation: a `jwks_uri` fetched through fosite follows fosite's key cache and refetches on an unknown `kid`. Builder confirms the behaviour in a test.
- Shared `jti` namespace: fosite passes only the `jti`, so ids are unique across clients. Collisions need unguessable ids, so this is accepted.
