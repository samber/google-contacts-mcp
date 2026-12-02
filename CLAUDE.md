# google-contacts-mcp

## Purpose

- Remote, multi-tenant MCP server exposing user's Google Contacts to Claude and ChatGPT.
- OAuth 2.1 authorization server toward MCP clients (ory/fosite); confidential OAuth client toward Google (People API v1).
- One Go binary, one SQLite file, exactly one instance. Contact data never touches disk.
- Module `github.com/samber/google-contacts-mcp`, binary `google-contacts-mcp`, `go 1.26` in `go.mod`, `CGO_ENABLED=0`.

## Package map

- `cmd/google-contacts-mcp`: subcommands `serve`, `genkey`, `rekey`, `disconnect`, `version`; wiring.
- `internal/brand`: the site's `tokens.css`, `favicon.svg` and Schibsted Grotesk font (OFL), embedded for the authorization pages; `Branding(siteURL)` returns them. Tests keep the copies byte-identical to `site/`.
- `internal/config`: flags plus env vars named after the flags, per-command required values.
- `internal/contacts`: contact model, People API mapping, enrich/merge rules, typed errors.
- `internal/crypto`: rotatable AES-256-GCM keyring (`keyid:base64`).
- `internal/google`: Google OAuth exchange, per-user token source, People API client.
- `internal/jobs`: per-minute flush of batched `last_seen_at` (`TouchUser` only writes memory; `Store.Close` flushes too), hourly expired-row cleanup, daily 180-day inactive-user purge (guarded against reconnects), purge of clients unused 180 days or never used after 24 h.
- `internal/limits`: per-user read/write token buckets, per-user write lock.
- `internal/mcpauth`: shared OAuth authorization server package, canonical copy. Copied byte-identical (import prefix aside) into trakt-mcp and car-mcp. `SOURCE` records the tree hash; `TestTreeMatchesSource` fails on a local edit.
- `internal/oauth`: authorization server: metadata, CIMD, DCR, consent, Google callback, token, revoke. `jwks.go` holds key-set validation and the SSRF-guarded `jwks_uri` fetcher for `private_key_jwt` clients. `checkAuthorizeShape` (`flow.go`) refuses a repeated or oversized authorization parameter before anything is stored.
- `internal/obs`: Prometheus metrics, per-call tool logging.
- `internal/store`: SQLite store, embedded migrations, fosite storage (including the single-use `jti` table for client assertions), users and encrypted Google tokens. `Open` refuses, before migrating, a database recording a migration this binary does not embed (`ErrUnknownMigration`); such a file is never deleted.
- `internal/tools`: MCP server, its `instructions` for client models, and twelve contact tools. `list_contacts` `group` filter scans `connections.list` pages (no Google group filter exists) behind its own `g1.` page token. `runTool` recovers a panicking tool call into `internal error`, logged at error with its stack, never the panic value. `handle` recovers a panic after it (call log, metrics, error mapping) the same way; a panic in that recovery's own log line is dropped.
- `internal/web`: HTTP mux (MCP, OAuth), `GET /` redirect to `--site-url`, `GET /.well-known/openai-apps-challenge` (only with `--openai-apps-challenge`), metrics basic auth. Renders no page.
- `plugin/openai/`: ChatGPT/Codex plugin package (`.agent-plugin/plugin.json`, `.mcp.json`, icon); `make plugin-openai` zips it into `dist/`. `internal/tools/plugin_test.go` checks that the manifest names `.mcp.json`, that `.mcp.json` holds only `mcpServers` (`TestOpenAIPluginPackage`) and that the icon is a copy of `site/public/web-app-manifest-512x512.png` (`TestOpenAIPluginIconMatchesSiteIcon`). Submission steps for it and for the Claude connector: `docs/directory-submission.md`.
- `site/`: Astro website (landing page, privacy policy, terms of service) for the hosted instance; own gates and rules in `site/CLAUDE.md`.

## Gates

Run all four before every commit. `Makefile` has no `gofmt` or `vet` target; run those directly.

```sh
gofmt -l .            # must print nothing
go vet ./...
make lint             # golangci-lint run
make test             # go test -race -v ./...
```

Run `make plugin-openai` whenever anything in `plugin/openai/` changes, or a tool name, title or description changes. Bump `version` in `plugin/openai/.agent-plugin/plugin.json` first: OpenAI rejects a changed package with an old version. Then upload `dist/google-contacts-openai-plugin.zip` in the OpenAI portal.

Other `make` targets: `build`, `coverage` (writes `cover.out`, `cover.html`), `bench`, `watch-test`, `tools`, `lint-fix`, `mcpauth-source`, `audit`, `outdated`, `weight`.

## CI and automation

- `.github/workflows/test.yml`: push to `main` and PRs; matrix Go `go.mod` + `stable`; runs `make build`, `make test`, `make coverage`, uploads to Codecov on `stable`.
- `.github/workflows/lint.yml`: push to `main`, PRs, weekly cron, manual; `golangci-lint-action` with `.golangci.yml` on Go `stable`. Linter version not pinned.
- `.github/workflows/security.yml`: push to `main`, PRs, weekly cron, manual; Bearer, CodeQL, two Trivy jobs (ignore list in `.trivyignore`, empty). `govulncheck` job commented out.
- `.github/workflows/release.yml`: manual dispatch with a `semver` input (owner only); runs `make test`, tags, creates a GitHub release. Publishes no binary and no Docker image.
- `.github/workflows/dependabot-automerge.yaml`: auto-merge (squash) of Dependabot `github_actions` PRs only.

## Shared package rule

- Edit `internal/mcpauth` only in this repository: the other copies are overwritten on every sync.
- After an edit:
  1. Run `make mcpauth-source`.
  2. Run the gates.
  3. Commit the edit and `SOURCE` together.
  4. Run `scripts/sync-mcpauth.sh <target-module-root> <target-import-prefix>` for each target.
- `SOURCE` holds `commit` and `tree`. Only `tree` is checked. In GC, `commit` is the base the edit sits on (informational, outside the hash); copies get GC's HEAD at sync time.
- Hidden files (`.DS_Store`) are neither hashed nor copied.
- The script refuses: a target that is GC or lies inside it, a prefix not ending in `/internal/mcpauth`, a target `go.mod` whose module differs from the prefix, uncommitted changes, a stale `SOURCE`. It then replaces the target directory wholesale and rewrites the import prefix.

## Domain jargon

- **CIMD**: Client ID Metadata Document. `client_id` is `https://` URL; server fetches JSON (SSRF guard, 5 s, 64 KiB, cached up to 24 h, served stale max 7 days on an outage, dropped on 404/410/400 or on a 200 with an invalid document).
- **DCR**: Dynamic Client Registration (RFC 7591), `POST /oauth/register`, public clients only, `--enable-dcr`.
- **`private_key_jwt`**: confidential client authentication (RFC 7523). A CIMD document declaring it names `jwks` or `jwks_uri` and one of RS256, PS256, ES256. The client signs a `client_assertion` with `aud` `<base-url>/oauth/token` at `/oauth/token` and `/oauth/revoke`; each `jti` works once. Public clients (`none`, every DCR client) stay PKCE-only and are refused if they send an assertion. Keys whose `use` is not `sig` are dropped and a missing `use` becomes `sig` (`keepSignatureKeys`): fosite verifies with `sig` keys only.
- **PKCE**: Proof Key for Code Exchange. S256 only, toward clients and toward Google.
- **RFC 9207 `iss`**: issuer parameter added to every authorization response.
- **RFC 8707 `resource`**: must equal `<base-url>/mcp`; tokens get that audience.
- **RFC 9728**: protected-resource metadata at `/.well-known/oauth-protected-resource` and `/.well-known/oauth-protected-resource/mcp`.
- **People API `resourceName`**: contact id (`people/c123`); groups are `contactGroups/abc`. Tools accept only these two shapes.
- **CONTACT source etag**: etag of person's `CONTACT` source; updates must send current one, stale etag = `failedPrecondition`.
- **Testing mode**: unverified Google app; max 100 test users, Google refresh tokens expire 7 days after consent.
- **Network volume**: the SQLite file may sit on a mounted network filesystem, so journal mode is DELETE, not WAL. No replication or backup ships with the project.

## Conventions

- Never log contact data, tool arguments or results above `debug`. Never log tokens, codes, secrets or Google response bodies.
- No magic numbers or strings inline: named constants, each with one-line "why" comment.
- Never ignore error. Structured `slog` logging.
- User deletion runs explicit `deleteUserChildren` list (`internal/store/users.go`); add every new per-user table to it.
- Every tool needs a `title` and explicit `readOnlyHint`, `destructiveHint`, `openWorldHint`: Claude's and OpenAI's directories reject tools without them (`TestToolAnnotations`).
- Flags must stay in sync with the configuration table in `docs/self-hosting.md`.
- Conventional Commits.

## References

- Design spec: `docs/superpowers/specs/2026-11-19-google-contacts-mcp-design.md`
- Roadmap: GitHub issues labelled `enhancement`
