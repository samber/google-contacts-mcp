# Shared MCP Auth Package (GC) Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Build `internal/mcpauth`, the canonical shared authorization package with its conformance suite, and switch google-contacts-mcp to it.

**Architecture:** One package owns the OAuth 2.1 authorization server toward MCP clients (discovery, CIMD, DCR, client auth, authorize, token, revoke, pages, storage). The app plugs in its upstream sign-in (Google) and branding through a small interface. A conformance suite inside the package encodes the standard; an edit guard (hash in `SOURCE`) prepares the copies into trakt-mcp and car-mcp, which get their own plans after this one lands.

**Tech Stack:** Go 1.26, ory/fosite v0.49, go-jose v3, modernc SQLite (DELETE journal), `html/template`, stdlib `testing` (no testify), `httptest`.

**Spec:** `docs/superpowers/specs/2026-12-02-shared-mcp-auth-design.md` (read it first; every rule below comes from it).

## Global Constraints

- Behaviour rules: section "The standard" of the spec, verbatim; each rule gets a conformance case.
- Reference implementations to port (read, do not import): car-mcp `tesla/internal/oauth/{authmethod,clientauth,guarded,jwks,flow,clients}.go` for the floor; trakt-mcp `internal/oauth/cimd.go` for the auth method choice.
- Numbers: `state` ≤ 512 B; other authorize params ≤ 4 KiB; `resource` repeats ≤ 4; RSA 2048 to 4096; EC P-256; ≤ 20 keys; assertion ≤ 8 KiB and lifetime ≤ 1 h; CIMD 5 s, 64 KiB, cache ≤ 24 h, stale ≤ 7 days (outage only); key sets cached 5 min to 24 h, stale ≤ 24 h (transient only), unknown-`kid` refetch ≤ 1/min per URL, cache ≤ 1000 entries; pending sign-ins 10 min; refresh lifetime from config (GC: 180 days).
- No clock skew allowance on `iat`/`nbf`: fosite's own `verifyIat` has none, so a leeway in our checks buys nothing.
- Tables prefixed `auth_`; migrations named `mcpauth/NNN_*.sql` in the app's `schema_migrations`.
- Package license MIT (`internal/mcpauth/LICENSE`); embedded font keeps its OFL license file.
- Repo conventions: named constants with a one-line "why" comment, never ignore errors, structured `slog`, never log tokens, codes, documents or assertions above `debug`; comments describe current code only.
- Gates before every commit: `gofmt -l .` empty, `go vet ./...`, `make lint`, `make test`.
- Commits: Conventional Commits, author and committer Samuel Berthe, no attribution trailer.

## Review Focus

- A client name holding bidi overrides, zero-width characters or 300 characters: the consent page shows it escaped and truncated, and shows the client host in ASCII (punycode) next to it. Test in Task 8.
- A registered redirect `https://App.Example.com/cb` and a request for `https://app.example.com/cb`: host compared case-insensitively, path exactly. Test in Task 6.
- An app step abandoned (TS-style e-mail form never submitted): the pending row, with the app data inside, is deleted after 10 minutes by `DeleteExpired`. Test in Task 6.
- An agent retrying a refresh after a network timeout (same refresh token twice within a second): the plan pins fosite's behaviour (second use answers `invalid_grant` and revokes the family) with a test, and the executor reports it to the owner before the switch PR merges, since it logs the user out. Test in Task 7.
- An agent whose clock runs ahead: an assertion with `iat` 5 s in the future answers `invalid_client` with a description naming `iat`, not a 500. Test in Task 5.

---

## File Structure

`internal/mcpauth/` (canonical; copied as-is later):

| File | Responsibility |
|---|---|
| `LICENSE`, `README.md`, `SOURCE` | MIT notice; the standard in short with a link to the spec; canonical commit and tree hash |
| `config.go` | `Config`, `Branding`, defaults, validation |
| `upstream.go` | `Upstream` interface, `Pending`, `FinishResult`, kinds |
| `store.go`, `store_fosite.go`, `migrations/001_init.sql` | `Store`, migrations FS, fosite storage, cleanup, user deletion |
| `guarded.go` | SSRF-guarded HTTP client (loopback allowed only in tests) |
| `cimd.go`, `clients.go` | CIMD fetch and cache, client resolver (fail-closed on refused documents) |
| `jwks.go`, `authmethod.go` | key-set validation and fetch; auth method and key rules for CIMD and DCR |
| `dcr.go` | `POST /oauth/register` |
| `clientauth.go` | `private_key_jwt` checks before fosite, `jti` scoping |
| `flow.go`, `pending.go` | authorize, consent, callback, resume, app-initiated sign-ins |
| `token.go`, `verifier.go` | token and revoke endpoints, bearer verifier, `UserID` |
| `metadata.go` | RFC 8414 and RFC 9728 documents, `WWW-Authenticate` |
| `pages.go`, `templates/*.html`, `assets.go` | layout, consent, error pages; CSS and font routes; security headers |
| `server.go` | `New`, `Mount`, wiring of the above |
| `hash.go`, `hash_test.go` | edit guard |
| `conformance/conformance.go`, `conformance/fake.go` | `Run(t, Factory)`, fake upstream, fake CIMD host |

GC side: `internal/googleauth/` (Google upstream adapter), `internal/brand/` (embedded site design files), `scripts/sync-mcpauth.sh`, store migration `003_mcpauth_switch.sql`, wiring in `cmd/google-contacts-mcp/serve.go`. Removed at the switch: `internal/oauth/`, `internal/store/oauth.go` and their tests.

---

### Task 1: Package skeleton, discovery and the conformance harness

**Files:**
- Create: `internal/mcpauth/{LICENSE,README.md,config.go,upstream.go,metadata.go,server.go}`, `internal/mcpauth/conformance/{conformance.go,fake.go}`, `internal/mcpauth/conformance_test.go`

**Interfaces:**
- Produces:
  - `type Config struct { Issuer, Resource, Scope, ScopeSentence string; RefreshTTL time.Duration; EnableDCR bool; Branding Branding; Secret []byte; Logger *slog.Logger; Metrics Metrics; Now func() time.Time; InsecureAllowLoopbackFetch bool }` (`Resource` = `Issuer + "/mcp"`; the last field exists for tests only and is refused by `New` unless `testing.Testing()`).
  - `type Branding struct { ProductName, SiteURL, PrivacyURL, TermsURL string; TokensCSS, FontWOFF2, LogoSVG []byte }`
  - `type Metrics interface { ClientAuth(result string); KeySetFetch(result string); DocumentRefused(reason string); Grant() }`
  - `type Upstream interface { Start(w http.ResponseWriter, r *http.Request, p *Pending) error; Finish(w http.ResponseWriter, r *http.Request, p *Pending) (FinishResult, error) }`
  - `type FinishResult struct { UserID string; AppStep bool }` (`AppStep` true: the app wrote the response and stored data with `p.SetAppData`; it later calls `Server.Resume`).
  - `func New(cfg Config, st *Store, up Upstream) (*Server, error)`; `func (s *Server) Mount(mux *http.ServeMux)`; `func (s *Server) ResourceMetadataURL() string`
  - `package conformance`: `type Factory func(t *testing.T, up mcpauth.Upstream, opts mcpauth.Config) *httptest.Server`; `func Run(t *testing.T, f Factory)`; `func NewFakeUpstream(userID string) *FakeUpstream`; `func NewFakeClientHost(t *testing.T) *ClientHost` (TLS server serving CIMD documents and key sets the cases edit).

- [ ] **Step 1: Write the failing test** `TestConformance` in `internal/mcpauth/conformance_test.go`, which builds a minimal app (mux plus `Mount`) through a `Factory` and calls `conformance.Run`. First cases in `Run`: `Discovery/AuthorizationServerMetadata` (fields `issuer`, `authorization_endpoint`, `token_endpoint`, `registration_endpoint` when DCR is on, `revocation_endpoint`, `code_challenge_methods_supported == ["S256"]`, `token_endpoint_auth_methods_supported == ["none","private_key_jwt"]`, `token_endpoint_auth_signing_alg_values_supported` and `revocation_endpoint_auth_signing_alg_values_supported == ["RS256","PS256","ES256"]`, `authorization_response_iss_parameter_supported == true`, `client_id_metadata_document_supported == true`), `Discovery/ProtectedResourceBothPaths` (same JSON at `/.well-known/oauth-protected-resource` and `.../mcp`, `resource` = Resource), `Discovery/UnauthenticatedMCPChallenge` (401 with `WWW-Authenticate: Bearer resource_metadata="<ResourceMetadataURL>"`).
- [ ] **Step 2: Run** `go test ./internal/mcpauth/...` and confirm it fails to compile or fails on the first case.
- [ ] **Step 3: Implement** the types above, `New` (validates `Issuer` https or loopback http, non-empty `Scope`, `Secret` ≥ 32 bytes), `Mount` with the two metadata handlers, and the 401 helper used by the verifier later; `README.md` holds the standard's rule list in one screen and links the spec.
- [ ] **Step 4: Run** the tests; all three cases pass. Run the gates.
- [ ] **Step 5: Commit** `feat(mcpauth): add the package skeleton, discovery and conformance harness`.

### Task 2: Storage and migrations

**Files:**
- Create: `internal/mcpauth/{store.go,store_fosite.go,migrations/001_init.sql,store_test.go}`
- Port from: `internal/store/oauth.go` (fosite methods), car-mcp `tesla/internal/store/oauth.go` (hashed `jti`)

**Interfaces:**
- Produces: `func OpenStore(db *sql.DB, now func() time.Time) *Store`; `func Migrations() fs.FS` (files `mcpauth/001_init.sql`); fosite storage methods with today's names and signatures (`CreateAuthorizeCodeSession` … `RotateRefreshToken`); `SaveClient`, `ClientByID`, `DeleteCachedDocument(ctx, id string) error` (deletes the cached CIMD document only, never tokens); `SavePending`, `TakePending`; `ClientAssertionJWTValid`, `SetClientAssertionJWT` keyed by `sha256(clientID + "\x00" + jti)`; `DeleteExpired(ctx, now) (int, error)`; `PurgeUnusedClients(ctx, usedBefore, neverUsedBefore time.Time) (int, error)`; `DeleteUserRows(ctx context.Context, tx *sql.Tx, userID string) error`.
- Tables: `auth_clients` (with `source` = `dcr` or `cimd`, `token_endpoint_auth_method`, `jwks` JSON, `signing_alg`), `auth_tokens`, `auth_pending` (with `kind` and `app_data`), `auth_assertion_jtis` (`jti_hash BLOB PRIMARY KEY`, `expires_at`), every table with `created_at`, no `ON DELETE CASCADE`.

- [ ] **Step 1: Write failing tests** `TestStore_MigrationsNamespaced` (every file name starts `mcpauth/`), `TestStore_JTIScopedPerClient` (same `jti` from two clients both accepted once, replay refused), `TestStore_DeleteCachedDocumentKeepsTokens` (tokens of a CIMD client survive `DeleteCachedDocument`), `TestStore_DeleteUserRowsInCallerTx` (rows gone only after the caller commits; rolled back with it), `TestStore_DeleteExpiredRemovesPendingAppData` (Review Focus: an abandoned app step is gone after 10 min).
- [ ] **Step 2: Run** them; they fail.
- [ ] **Step 3: Implement** the store; the migration SQL follows today's GC schema with the renames above.
- [ ] **Step 4: Run** the tests and the gates.
- [ ] **Step 5: Commit** `feat(mcpauth): add the package store and migrations`.

### Task 3: CIMD, key sets and auth method rules

**Files:**
- Create: `internal/mcpauth/{guarded.go,cimd.go,clients.go,jwks.go,authmethod.go}` and their tests

**Interfaces:**
- Consumes: `Store` (Task 2), `Config.InsecureAllowLoopbackFetch`
- Produces: `type ClientResolver` with `GetClient(ctx, id string) (fosite.Client, error)` (fosite-facing); `func ValidateKeySet(set *jose.JSONWebKeySet) error` (normalizes `use`, enforces key limits); `func ChooseAuthMethod(doc ClientDocument) (method string, err error)`.

- [ ] **Step 1: Write failing conformance cases** in `Run`: `CIMD/InlineJWKSAccepted`, `CIMD/JWKSURIOtherHostAccepted`, `CIMD/NoneWithKeysAcceptedKeysDropped`, `CIMD/AuthMethodFromSupportedList` (no singular field, list `["none","private_key_jwt"]` → `none`), `CIMD/SigningAlgOptional`, `CIMD/RefusedDocumentFailsClosedThenRecovers` (valid → token works; document becomes invalid 200 → token use fails, refresh fails; document fixed → same token works again), `CIMD/StaleOnOutageOnly` (5xx serves cached; 404 drops), `Keys/WeakRSARefused` (1024 bits), `Keys/NonP256Refused`, `Keys/TooManyRefused` (21 keys), `Keys/EmptyUseBecomesSig`, `Keys/UnknownKidRefetchThrottled` (two unknown `kid` within a minute → one fetch), `Fetch/LoopbackRefusedWithoutTestFlag`, `Logging/RefusedDocumentNotLogged` (a refused document containing a marker string: no log record at `info` or above contains the marker; the record carries the client id and an error class).
- [ ] **Step 2: Run**; they fail.
- [ ] **Step 3: Implement** by porting car-mcp's `guarded.go`, `jwks.go`, `authmethod.go`, `clients.go`, then applying the lenient changes of the spec (inline `jwks`, no same-host rule, `none` with keys accepted, alg optional, supported-list choice from trakt-mcp `cimd.go`); a refused document calls `Store.DeleteCachedDocument` and counts `Metrics.DocumentRefused`.
- [ ] **Step 4: Run** cases and gates.
- [ ] **Step 5: Commit** `feat(mcpauth): resolve CIMD clients and validate their keys`.

### Task 4: Dynamic client registration

**Files:**
- Create: `internal/mcpauth/{dcr.go,dcr_test.go}`

**Interfaces:**
- Consumes: `ValidateKeySet`, `ChooseAuthMethod`, `Store.SaveClient`

- [ ] **Step 1: Write failing cases**: `DCR/PublicClient` (201, `token_endpoint_auth_method: none`), `DCR/PrivateKeyJWTInlineJWKS` (201; the stored key set is normalized), `DCR/PrivateKeyJWTJWKSURI`, `DCR/ClientSecretRefused` (`client_secret_basic` and `client_secret_post` → 400 `invalid_client_metadata`), `DCR/Disabled` (`EnableDCR` false → no `registration_endpoint`, 404), `DCR/RedirectRules` (https any host; http loopback; `cursor://x`-style private-use scheme with a dot; non-ASCII host refused).
- [ ] **Step 2: Run**; they fail.
- [ ] **Step 3: Implement** `dcr.go` (port GC `RegisterHandler` and car-mcp's DCR key handling).
- [ ] **Step 4: Run** cases and gates.
- [ ] **Step 5: Commit** `feat(mcpauth): register public and private_key_jwt clients`.

### Task 5: Client authentication at token and revoke

**Files:**
- Create: `internal/mcpauth/{clientauth.go,clientauth_test.go}`

**Interfaces:**
- Produces: the fosite client-auth wrapper used by `token.go` and the revoke handler (port of car-mcp `clientauth.go`).

- [ ] **Step 1: Write failing cases**: `Assertion/AudTokenURL` and `Assertion/AudIssuer` accepted; `Assertion/AudOther` refused; `Assertion/Oversized` (8 KiB + 1); `Assertion/SubMismatch`; `Assertion/IATFuture` (5 s ahead → `invalid_client`, description names `iat`, status 401, never 500; Review Focus); `Assertion/LifetimeOverOneHour` (`invalid_client`); `Assertion/JTIReplay`; `Assertion/PublicClientSendingAssertion` refused; `Assertion/HS256Refused`.
- [ ] **Step 2: Run**; they fail.
- [ ] **Step 3: Implement** the port, accepting `aud` equal to the token endpoint URL or the issuer.
- [ ] **Step 4: Run** cases and gates.
- [ ] **Step 5: Commit** `feat(mcpauth): authenticate private_key_jwt clients before fosite`.

### Task 6: Authorization flow, upstream seam and pending sign-ins

**Files:**
- Create: `internal/mcpauth/{flow.go,pending.go,flow_test.go}`

**Interfaces:**
- Consumes: `Upstream`, `Store.SavePending/TakePending`, `ClientResolver`
- Produces: `type Pending struct { ID, Kind string; /* unexported form, csrf */ }` with `func (p *Pending) SetAppData(b []byte)`, `func (p *Pending) AppData() []byte`; `const KindMCP = "mcp"`; `func (s *Server) Resume(w http.ResponseWriter, r *http.Request, pendingID, userID string)`; `func (s *Server) BeginSignIn(w http.ResponseWriter, r *http.Request, kind string, appData []byte) error` (non-MCP sign-ins; the callback hands any kind other than `mcp` to `Upstream.Finish` and never issues a code).

- [ ] **Step 1: Write failing cases**: `Authorize/StateTooLong` (513 B), `Authorize/ParamTooLong` (4 KiB + 1), `Authorize/RepeatedParam`, `Authorize/ResourceRepeatedFiveTimes` refused and four accepted, `Authorize/NoScopeGetsProductScope`, `Authorize/UnknownScopesIgnored` (`openid offline_access other` → granted scope is the product's, reported in the token response), `Authorize/NoResourceGetsMCPAudience`, `Authorize/WrongResourceInvalidTarget`, `Authorize/PKCERequired` and `Authorize/PlainPKCERefused`, `Authorize/RedirectHostCaseInsensitive` (Review Focus), `Authorize/LoopbackAnyPort`, `Authorize/NonASCIIRedirectHostRefused`, `Authorize/IssParameterPresent`, `Authorize/CSRFCookieRequired`, `Upstream/AppStepThenResume` (fake upstream returns `AppStep`, later `Resume` issues the code), `Upstream/NonMCPKindNeverIssuesCode`, `Upstream/CallbackErrorSanitized` (an `error` value with markup is logged as a class only).
- [ ] **Step 2: Run**; they fail.
- [ ] **Step 3: Implement** by porting GC `flow.go` with car-mcp's `checkAuthorizeShape` and `isAllowedRedirect`, moving every Google-specific step behind `Upstream`.
- [ ] **Step 4: Run** cases and gates.
- [ ] **Step 5: Commit** `feat(mcpauth): run the authorization flow through an upstream seam`.

### Task 7: Tokens, revocation and the bearer verifier

**Files:**
- Create: `internal/mcpauth/{token.go,verifier.go,token_test.go}`

**Interfaces:**
- Produces: `func (s *Server) Verifier() auth.TokenVerifier` (go-sdk `auth`); `func UserID(ctx context.Context) (string, bool)`.

- [ ] **Step 1: Write failing cases**: `Flow/PublicClientCodeAndRefresh`, `Flow/CIMDPrivateKeyJWTCodeAndRefresh`, `Flow/DCRPrivateKeyJWTCodeAndRefresh` (each: code exchange, `/mcp` call with the access token, refresh, call again), `Refresh/RotatesAndReuseRevokesFamily` (Review Focus: second use of the same refresh token → `invalid_grant` and the newer token is revoked too), `Refresh/LifetimeFromConfig`, `Revoke/AccessAndRefresh`, `Verifier/AudienceChecked`, `Verifier/UserIDInContext`.
- [ ] **Step 2: Run**; they fail.
- [ ] **Step 3: Implement** by porting GC `token.go` and the verifier part of `provider.go`.
- [ ] **Step 4: Run** cases and gates.
- [ ] **Step 5: Commit** `feat(mcpauth): issue, refresh and revoke tokens`.

### Task 8: Pages built from the landing page

**Files:**
- Create: `internal/mcpauth/{pages.go,assets.go,templates/layout.html,templates/consent.html,templates/error.html,pages_test.go}`, `internal/brand/{brand.go,tokens.css,favicon.svg,schibsted-grotesk-latin-wght-normal.woff2,OFL.txt,brand_test.go}`

**Interfaces:**
- Produces: `func (s *Server) RenderPage(w http.ResponseWriter, r *http.Request, status int, name string, data any)` (the shared layout for app pages such as TS's e-mail form); routes `/oauth/assets/tokens.css` and `/oauth/assets/font.woff2` with long cache headers; `brand.Branding() mcpauth.Branding` in GC.

- [ ] **Step 1: Write failing tests**: `TestBrand_TokensMatchSite` and `TestBrand_LogoMatchesSiteFavicon` (bytes equal to `site/src/styles/tokens.css` and `site/public/favicon.svg`); `TestPages_SecurityHeaders` (`Content-Security-Policy` contains `default-src 'none'`, `style-src 'self'`, `font-src 'self'`, `img-src 'self' data:`, `form-action 'self'`, `frame-ancestors 'none'`; no `script-src`); `TestPages_ConsentShowsClientHost`; `TestPages_HostileClientName` (Review Focus: bidi overrides and zero-width characters stripped, name truncated to 80 characters, host rendered in ASCII); `TestPages_NoThirdPartyURL` (rendered HTML references only the issuer's origin and `Branding.SiteURL` links).
- [ ] **Step 2: Run**; they fail.
- [ ] **Step 3: Implement** the templates: one centered card on `var(--desk)`, header and footer mirroring `site/src/components/Header.astro` and `Footer.astro`, the site's type scale and button styles from `tokens.css`, light and dark from the tokens, phone first. Copy the font from `site/node_modules/@fontsource-variable/schibsted-grotesk/files/schibsted-grotesk-latin-wght-normal.woff2` after `npm ci` in `site/`, with its OFL license.
- [ ] **Step 4: Run** tests and gates. Render screenshots of consent and error pages (phone 390 px and desktop 1280 px, light and dark) with Playwright at deviceScaleFactor 2, next to the landing page hero, and send them to the owner; the switch PR waits for approval.
- [ ] **Step 5: Commit** `feat(mcpauth): render consent and error pages from the site design`.

### Task 9: Edit guard and sync script

**Files:**
- Create: `internal/mcpauth/{hash.go,hash_test.go,SOURCE}`, `scripts/sync-mcpauth.sh`
- Modify: `Makefile` (target `mcpauth-source`), `CLAUDE.md`

**Interfaces:**
- Produces: `func TreeHash(root fs.FS, importPrefix string) (string, error)` (SHA-256 over sorted file paths and contents, excluding `SOURCE`, with `importPrefix` replaced by `MCPAUTH_PREFIX`); `SOURCE` format: two lines, `commit <sha>` and `tree <hex>`.

- [ ] **Step 1: Write failing test** `TestTreeMatchesSource` (recomputes the hash of the package directory with this module's import prefix and compares it with `SOURCE`; failure message: "internal/mcpauth was edited in place: edit it in google-contacts-mcp and run scripts/sync-mcpauth.sh").
- [ ] **Step 2: Run**; it fails.
- [ ] **Step 3: Implement** `hash.go`, `make mcpauth-source` (rewrites `SOURCE` from the current tree in GC only), and `scripts/sync-mcpauth.sh <target-module-root> <target-import-prefix>` (copies the tree, rewrites the import prefix, keeps `SOURCE`). Add a CLAUDE.md rule: edit `internal/mcpauth` only in GC, then sync.
- [ ] **Step 4: Run** test and gates; run the script into a temp copy of trakt-mcp and run `go test ./internal/mcpauth/...` there: it passes untouched and fails after a one-byte edit.
- [ ] **Step 5: Commit** `build(mcpauth): guard copies with a source hash and add the sync script`.

### Task 10: Switch google-contacts-mcp

**Files:**
- Create: `internal/googleauth/{upstream.go,upstream_test.go}`, `internal/store/migrations/003_mcpauth_switch.sql`, `cmd/google-contacts-mcp/conformance_test.go`
- Modify: `cmd/google-contacts-mcp/serve.go`, `internal/store/store.go` (apply `mcpauth.Migrations()` in the runner), `internal/store/users.go` (`DeleteUser` calls `DeleteUserRows` inside its tx; drop `oauth_tokens` from `deleteUserChildren`), `internal/jobs/jobs.go`, `internal/tools` (verifier and `UserID` from `mcpauth`), `docs/security.md`, `docs/self-hosting.md`, `README.md`, `CLAUDE.md`
- Delete: `internal/oauth/`, `internal/store/oauth.go`, `internal/store/migrations/002_client_assertions.sql` effects are superseded by 003 (the file stays; migrations are never deleted)

**Interfaces:**
- Consumes: everything above.
- Produces: `googleauth.New(cfg config.Config, st *store.Store, up *google.Upstream, v *oidc.IDTokenVerifier) mcpauth.Upstream` (Start: Google redirect with PKCE and nonce; Finish: ID token check, `--allowed-domains`, Google token save, returns the user id).

- [ ] **Step 1: Write failing tests**: `TestConformanceGC` (runs `conformance.Run` against the real GC wiring with a fake Google), `TestMigration003KeepsDCRClients` (a database at migration 002 with one DCR client and tokens: after open, the client is in `auth_clients`, every token, pending row, `jti` row and CIMD row is gone, users and Google tokens remain, and reopening the file does not raise `ErrUnknownMigration` for the `mcpauth/` entries), `TestGoogleUpstream_AllowedDomains` (ported from today's flow tests).
- [ ] **Step 2: Run**; they fail.
- [ ] **Step 3: Implement** the adapter and migration, rewire `serve.go`, delete the old packages, and update docs: `docs/security.md` gets the standard's sections; `docs/self-hosting.md` and `README.md` state that every user re-authorizes their assistant once after this release; CLAUDE.md package map and jargon point to `internal/mcpauth/README.md`.
- [ ] **Step 4: Run** all gates and `make test`; then run the full conformance suite once more and check the screenshots were approved.
- [ ] **Step 5: Commit** `feat(auth)!: move google-contacts-mcp to the shared mcpauth package` with a body naming the one-time reconnect.

---

## After this plan

- Plan 2 (trakt-mcp) and plan 3 (car-mcp): copy by hand (GC CLAUDE.md, "Shared package rule"), write the Trakt and Tesla upstream adapters (Tesla: e-mail app step and `/web/login` through `BeginSignIn`), branding, the switch migration, docs. Before writing them, run the conformance suite against each server's current wiring (report only, not committed) to list the behaviour changes each switch brings.
