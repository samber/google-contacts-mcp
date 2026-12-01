# CIMD clients with private_key_jwt Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Accept CIMD clients that declare `private_key_jwt`, verify their `client_assertion` at `/oauth/token` and `/oauth/revoke`, and switch the ChatGPT plugin back to `cimd`.

**Architecture:** Client auth method, algorithm and keys travel in the existing `oauth_clients.metadata` JSON (no column change). `store.OAuthClient` implements `fosite.OpenIDConnectClient`. fosite verifies assertions. A new `oauth_client_assertions` table makes `jti` single-use. A custom `JWKSFetcherStrategy` fetches `jwks_uri` through the SSRF-guarded CIMD client.

**Tech Stack:** Go, ory/fosite v0.49.0 (jose v3 types), SQLite (modernc), go-jose.

**Spec:** `docs/superpowers/specs/2026-12-01-cimd-private-key-jwt-design.md`

## Global Constraints

- Allowed assertion algorithms: `RS256`, `PS256`, `ES256`. `HS*` and `none` refused.
- `aud` of an assertion is `<base-url>/oauth/token` (fosite `TokenURL`).
- Public clients (`none`, every DCR client) behave exactly as before.
- Never log assertions, keys, or token request bodies.
- No magic numbers or strings: named constants, each with a one-line "why".
- Never ignore an error. Structured `slog`. Conventional Commits, no Claude mention.
- Gates before every commit: `gofmt -l .` (prints nothing), `go vet ./...`, `make lint`, `make test`.

## Review Focus

- Concurrent use of one assertion: exactly one request succeeds (Task 1).
- `private_key_jwt` client sending no assertion at the token endpoint is refused (Task 3).
- `none` client sending an assertion is refused (Task 3).
- `jwks_uri` pointing at a private address, or answering slowly, with 5xx, or with oversized JSON, never authenticates (Task 3).
- Repeated bad assertions cannot trigger an unbounded stream of outbound `jwks_uri` fetches (Task 3).
- `exp` far in the future cannot pin a `jti` row forever (Task 1).

---

### Task 1: Client model and assertion replay store

**Files:**
- Create: `internal/store/migrations/002_client_assertions.sql`
- Modify: `internal/store/oauth.go`
- Test: `internal/store/oauth_test.go`

**Interfaces:**
- Produces, in package `store`:
  - consts `AuthMethodNone = "none"`, `AuthMethodPrivateKeyJWT = "private_key_jwt"`.
  - fields on `OAuthClient`: `AuthMethod string` (empty reads as `none`), `SigningAlg string`, `JWKS *jose.JSONWebKeySet` (`github.com/go-jose/go-jose/v3`), `JWKSURI string`.
  - `OAuthClient` implements `fosite.OpenIDConnectClient`; `IsPublic()` is `false` only for `AuthMethodPrivateKeyJWT`.
  - `SaveClient` and `ClientByID` persist and restore the four fields through the metadata JSON.
  - `(*Store).ClientAssertionJWTValid(ctx, jti string) error` returns `fosite.ErrJTIKnown` when a live row exists.
  - `(*Store).SetClientAssertionJWT(ctx, jti string, exp time.Time) error` inserts atomically, returns `fosite.ErrJTIKnown` on a live duplicate, and refuses `exp` later than now plus `maxAssertionLifetime` (1 hour).
  - `DeleteExpired` also deletes expired assertion rows.

- [ ] **Step 1: Write failing tests** in `oauth_test.go`: `TestClientAssertionJWT_ReplayRefused` (second `Set` of the same jti returns `fosite.ErrJTIKnown`; `Valid` returns it too), `TestClientAssertionJWT_ConcurrentSet` (16 goroutines, exactly one nil error), `TestClientAssertionJWT_ReusableAfterExpiry`, `TestClientAssertionJWT_ExpTooFar` (now+1h refused? now+1h allowed; now+1h+1s refused), `TestClientAssertionJWT_ExpiredRowsDeleted` (via `DeleteExpired`), `TestOAuthClient_PrivateKeyJWTRoundTrip` (save then load keeps method, alg, jwks, jwks_uri), `TestOAuthClient_IsPublic` (none and empty true, `private_key_jwt` false). Remove the old `TestClientAssertionJWT_NoOp`.
- [ ] **Step 2: Run** `go test ./internal/store -run 'ClientAssertion|OAuthClient' -v`. Expected: FAIL.
- [ ] **Step 3: Write the migration**: `oauth_client_assertions(jti TEXT PRIMARY KEY, expires_at INTEGER NOT NULL) STRICT`, plus an index on `expires_at`.
- [ ] **Step 4: Implement** the interfaces above. `SetClientAssertionJWT` uses `INSERT ... ON CONFLICT (jti) DO UPDATE SET expires_at = excluded.expires_at WHERE oauth_client_assertions.expires_at < ?` (now) and treats zero rows affected as `fosite.ErrJTIKnown`.
- [ ] **Step 5: Run** the tests from step 2 and `go test ./internal/store`. Expected: PASS.
- [ ] **Step 6: Mutation check**: make `SetClientAssertionJWT` always return nil; `ReplayRefused` and `ConcurrentSet` must fail. Restore.
- [ ] **Step 7: Commit** `feat(store): track client assertion jti and carry private_key_jwt client keys`.

### Task 2: CIMD document parsing and validation

**Files:**
- Modify: `internal/oauth/cimd.go`
- Test: `internal/oauth/cimd_test.go`

**Interfaces:**
- Consumes: Task 1 `OAuthClient` fields and `store.AuthMethod*` constants.
- Produces: `clientMetadataDocument` gains `TokenEndpointAuthSigningAlg string`, `JWKSURI string`, `JWKS json.RawMessage`. `validateDocument` accepts `none` or `private_key_jwt`. `(*CIMDFetcher).Fetch` fills the new `OAuthClient` fields. Constants `maxJWKSKeys = 10`, `allowedSigningAlgs = []string{"RS256","PS256","ES256"}`. Exported `AllowedSigningAlgs() []string` for the metadata document.

- [ ] **Step 1: Write failing tests** (table test `TestValidateDocument_PrivateKeyJWT`): accepted with inline RS256 key, with ES256 key, with `jwks_uri`; refused: both `jwks` and `jwks_uri`, neither, `HS256`, `none` alg, missing alg, alg/key-type mismatch (ES256 with an RSA key), key with private member (`d`), more than `maxJWKSKeys` keys, `http://` `jwks_uri`, `jwks_uri` with userinfo or fragment, unknown auth method (`client_secret_basic`). Also: `none` client carrying `jwks` stores no keys.
- [ ] **Step 2: Run** `go test ./internal/oauth -run 'ValidateDocument|CIMD' -v`. Expected: FAIL.
- [ ] **Step 3: Implement** the validation in `validateDocument`; parse `JWKS` into `jose.JSONWebKeySet` (v3) and check `key.IsPublic()`, key type per alg family, and key count. Missing `token_endpoint_auth_signing_alg` is refused (the document must name its algorithm; fosite compares it exactly).
- [ ] **Step 4: Run** the oauth package tests. Expected: PASS.
- [ ] **Step 5: Commit** `feat(oauth): accept private_key_jwt in client metadata documents`.

### Task 3: fosite wiring, jwks_uri fetch, metadata

**Files:**
- Create: `internal/oauth/jwks.go`, `internal/oauth/jwks_test.go`
- Modify: `internal/oauth/provider.go`, `internal/oauth/metadata.go`, `internal/oauth/cimd.go`
- Test: `internal/oauth/flow_test.go`

**Interfaces:**
- Consumes: Tasks 1 and 2.
- Produces: `newJWKSFetcher(f *CIMDFetcher, now func() time.Time) *jwksFetcher` implementing `fosite.JWKSFetcherStrategy` (`Resolve(ctx, location string, ignoreCache bool) (*jose.JSONWebKeySet, error)`). Constants `jwksCacheTTL = time.Hour`, `jwksMinRefreshInterval = time.Minute` (a forced refetch for one URI is skipped, serving the cached set, when the previous fetch is younger). `(*CIMDFetcher).fetchJSON(ctx, rawURL string, maxBytes int64) ([]byte, error)` shared by CIMD and JWKS. `fosite.Config.JWKSFetcherStrategy` set in `New`. `asMetadata` lists `private_key_jwt` for token and revocation endpoints and adds `token_endpoint_auth_signing_alg_values_supported`.

- [ ] **Step 1: Write failing tests** in `jwks_test.go`: fetch through the guard refuses a loopback `httptest` URL unless `AllowPrivate`; 5xx, malformed JSON, oversized body, key count over the cap, private-key member all error; cache serves a second `Resolve` without a request; forced refresh within `jwksMinRefreshInterval` makes no request; forced refresh after the interval refetches (rotated key accepted).
- [ ] **Step 2: Write failing end-to-end tests** in `flow_test.go` reusing the existing flow helpers, with a test client whose CIMD document is served by `httptest` with `AllowPrivate`: valid `private_key_jwt` code exchange succeeds; same assertion twice refused; missing assertion refused; wrong key; `alg` mismatch; `HS256`; `exp` in the past; wrong `aud`; `iss` different from client id; `none` client sending an assertion refused; refresh grant and `/oauth/revoke` also need and accept an assertion; `jwks_uri` variant succeeds, and key rotation (new `kid` served after first success) succeeds after the refresh interval.
- [ ] **Step 3: Run** `go test ./internal/oauth -run 'JWKS|PrivateKeyJWT' -v`. Expected: FAIL.
- [ ] **Step 4: Implement** `jwks.go`, refactor the CIMD GET into `fetchJSON`, set `JWKSFetcherStrategy` in `New`, update metadata. Log verification failures at info through the existing `logTokenError`.
- [ ] **Step 5: Run** `go test -race ./internal/oauth`. Expected: PASS.
- [ ] **Step 6: Mutation checks**: skip the jti `Set`, widen the alg allow-list to include `HS256`, make `IsPublic` always true. Each must break a named test. Restore each.
- [ ] **Step 7: Commit** `feat(oauth): verify private_key_jwt client assertions`.

### Task 4: Plugin, docs, final gates

**Files:**
- Modify: `plugin/openai/.mcp.json`, `plugin/openai/.agent-plugin/plugin.json`, `CLAUDE.md`, `docs/self-hosting.md`, `docs/directory-submission.md`

- [ ] **Step 1:** Set `"mode": "cimd"` in `.mcp.json`; bump `version` to `1.0.2` in `plugin.json`.
- [ ] **Step 2:** `CLAUDE.md`: add `private_key_jwt` and `jti` to jargon, mention assertion verification in the `internal/oauth` and `internal/store` package lines. `docs/directory-submission.md`: the Auth row says the server speaks CIMD (public and `private_key_jwt`) and DCR. `docs/self-hosting.md`: note that `--enable-dcr` stays the fallback for clients without CIMD.
- [ ] **Step 3:** Run `make plugin-openai`, then all four gates plus `go test -race ./...` (use `-p 1` if ephemeral ports run out).
- [ ] **Step 4: Commit** `feat(plugin): register the ChatGPT client through CIMD`; push; open a draft PR.
