# google-contacts-mcp

## Purpose

- Remote, multi-tenant MCP server exposing user's Google Contacts to Claude and ChatGPT.
- OAuth 2.1 authorization server toward MCP clients (ory/fosite); confidential OAuth client toward Google (People API v1).
- One Go binary, one SQLite file, exactly one instance. Contact data never touches disk.
- Module `github.com/samber/google-contacts-mcp`, binary `google-contacts-mcp`, `go 1.26` in `go.mod`, `CGO_ENABLED=0`.

## Package map

- `cmd/google-contacts-mcp`: subcommands `serve`, `genkey`, `rekey`, `disconnect`, `version`; wiring.
- `internal/config`: flags plus env vars named after the flags, per-command required values.
- `internal/contacts`: contact model, People API mapping, enrich/merge rules, typed errors.
- `internal/crypto`: rotatable AES-256-GCM keyring (`keyid:base64`).
- `internal/google`: Google OAuth exchange, per-user token source, People API client.
- `internal/jobs`: per-minute flush of batched `last_seen_at` (`TouchUser` only writes memory; `Store.Close` flushes too), hourly expired-row cleanup, daily 180-day inactive-user purge (guarded against reconnects), purge of clients unused 180 days or never used after 24 h.
- `internal/limits`: per-user read/write token buckets, per-user write lock.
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

Other `make` targets: `build`, `coverage` (writes `cover.out`, `cover.html`), `bench`, `watch-test`, `tools`, `lint-fix`, `audit`, `outdated`, `weight`.

## CI and automation

- `.github/workflows/test.yml`: push to `main` and PRs; matrix Go `go.mod` + `stable`; runs `make build`, `make test`, `make coverage`, uploads to Codecov on `stable`.
- `.github/workflows/lint.yml`: push to `main`, PRs, weekly cron, manual; `golangci-lint-action` with `.golangci.yml` on Go `stable`. Linter version not pinned.
- `.github/workflows/security.yml`: push to `main`, PRs, weekly cron, manual; Bearer, CodeQL, two Trivy jobs (ignore list in `.trivyignore`, empty). `govulncheck` job commented out.
- `.github/workflows/release.yml`: manual dispatch with a `semver` input (owner only); runs `make test`, tags, creates a GitHub release. Publishes no binary and no Docker image.
- `.github/workflows/dependabot-automerge.yaml`: auto-merge (squash) of Dependabot `github_actions` PRs only.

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

## MCP tool design: batching

- Design tools around agent tasks, not API endpoints. Never mirror endpoints 1:1.
- Mutating tools take an array: `items` with `minItems: 1`. Single-item use is N=1. Never ship a unit tool next to its plural twin: overlapping tools degrade tool selection.
- Batch on the server. Never rely on the agent's parallel tool calls for throughput. Chunk to the upstream batch limit.
- Return one result per item: `index`, `status`, then `id` or an actionable error, plus a one-line summary ("48 created, 2 failed: items 7, 31"). Never claim atomicity unless tested.
- Destructive tools: set `destructiveHint: true`, use a lower cap, and default to `dry_run: true`, which returns what would change.
- Prefer idempotent workflow tools (upsert by natural key) over separate create and update, so retries after timeouts are safe.
- Reads: expose batch get by IDs, and keep search single-query. Support `response_format` (`concise` | `detailed`), default `concise`.
- Errors must be specific and actionable, with a correctly formatted example input.
- Never expose a generic `batch_operations` tool that mixes heterogeneous operation types.

### Latency and rate limits

- Batching increases the duration of a single tool call. Keep the worst case under the MCP client's request timeout. If it cannot fit, return partial results plus the remaining items.
- Parallelize the upstream HTTP requests a batch fans out to, using bounded concurrency. Exception: keep mutations serialized per tenant when the upstream requires it.
- Size `maxItems` from the upstream rate limits, not only from the upstream batch limit: one tool call must not be able to exhaust the per-minute quota on its own.
- On 429 or 503, retry with exponential backoff and jitter, and honor `Retry-After`. Reduce concurrency adaptively while rate limited, then ramp back up.
- Wait for `Retry-After` only if elapsed time + `Retry-After` + the estimated remaining work fits within the MCP client's request timeout. Otherwise, fail fast with a rate-limit error carrying `retry_after_seconds`, the completed items and the remaining items, so the agent can retry only what is left.

## References

- Design spec: `docs/superpowers/specs/2026-11-19-google-contacts-mcp-design.md`
- Roadmap: GitHub issues labelled `enhancement`
