# google-contacts-mcp

## Purpose

- Remote, multi-tenant MCP server exposing user's Google Contacts to Claude and ChatGPT.
- OAuth 2.1 authorization server toward MCP clients (shared package `internal/mcpauth`, ory/fosite); confidential OAuth client toward Google (People API v1).
- One Go binary, one SQLite file, exactly one instance. Contact data never touches disk.
- Module `github.com/samber/google-contacts-mcp`, binary `google-contacts-mcp`, `go 1.26` in `go.mod`, `CGO_ENABLED=0`.

## Package map

- `cmd/google-contacts-mcp`: subcommands `serve`, `genkey`, `rekey`, `disconnect`, `version`, listed once in `allCommands` (unknown-command message; a test checks `config.Usage` names each); wiring in `serve.go` (`authConfig`, `newApp`). `version.go` (the same file in the sibling servers, `binaryName` and comments naming the upstream aside): `main.version` from `-ldflags`, else the build info (module version, then the VCS revision), else `dev`; `userAgent()` (`google-contacts-mcp/<version>`) goes on every Google call. Shutdown (`shutdown.go`, byte-identical in the sibling servers, `shutdownTimeout` 1 minute in total): the jobs stop taking new work at the signal, `subscriptions/listen` streams end at once and no new Google token refresh starts (both on `draining`: `tools.Deps.Draining`, `google.UpstreamConfig.Draining`), other requests run to their end; at the drain deadline (1 minute minus `shutdownReserve`, 5 s) the ones still running are canceled and their handlers awaited (`inFlight`); then the jobs and the running refreshes end (`waitRefreshes`) and the store closes, within the same minute. A refresh still running at the drain deadline began before the signal, so its 30 s bound ends it inside the drain. `signalContext` restores the default signal handling at the first signal: a second one exits at once. A stop that cancels requests at that deadline makes `serve` exit non-zero, as a start or serve failure does. `TestConformanceGC` runs the shared suite against that wiring, Google faked.
- `internal/brand`: the site's `tokens.css`, `favicon.svg` and Schibsted Grotesk font (OFL), embedded for the authorization pages; `Branding(siteURL)` returns them. Tests keep the copies byte-identical to `site/`.
- `internal/config`: flags plus env vars named after the flags, per-command required values. `Usage` lists the subcommands (`commandsUsage`), the flags and the env-only secrets.
- `internal/contacts`: contact model, People API mapping, enrich/merge rules, typed errors.
- `internal/crypto`: rotatable AES-256-GCM keyring (`keyid:base64`).
- `internal/google`: Google OAuth exchange, per-user token source, People API client. Once `UpstreamConfig.Draining` closes, no token request starts (`ErrShuttingDown`, worded as Google unreachable); `Upstream.Wait` waits for the running refreshes. `UserAgentTransport` sets the User-Agent of every Google call, overriding the People client library's own. Every Google client refuses redirects (`NoRedirect`): a 3xx fails like any non-2xx answer, so the bearer or client secret never reaches another host.
- `internal/googleauth`: Google sign-in behind `mcpauth` (`mcpauth.Upstream`): redirect with PKCE and nonce; ID token, contacts scope and `--allowed-domains` checks; user and Google token save.
  - Refusals render `templates/google_error.html` in the shared layout (`PageTemplates`, `UsePages`).
  - `googletest/`: fake Google (authorization page, token endpoint, signed ID tokens, contact groups) for tests only.
- `internal/jobs`: per-minute flush of batched `last_seen_at` (`TouchUser` only writes memory; `Store.Close` flushes too), hourly `mcpauth` expired-row cleanup, daily 180-day inactive-user purge (guarded against reconnects), `mcpauth` purge of clients unused 180 days or never used after 24 h.
- `internal/limits`: per-user read/write token buckets, per-user write lock.
- `internal/mcpauth`: shared OAuth authorization server package, canonical copy: metadata, CIMD, DCR, consent, upstream callback, token, revoke, bearer verifier, per-user client list and revoke for app dashboards (`UserClients`, `RevokeUserClient`). Reference: `internal/mcpauth/README.md`.
  - Copied byte-identical (import prefix aside) into trakt-mcp and car-mcp. `SOURCE` records the tree hash; `TestTreeMatchesSource` fails on a local edit.
- `internal/obs`: Prometheus metrics, per-call tool logging. `Metrics.Auth()` maps `mcpauth.Metrics`; every metric and label value is listed in `docs/self-hosting.md`.
- `internal/store`: SQLite store, embedded migrations, users and encrypted Google tokens. `AuthStore` opens the `mcpauth` store on the same database.
  - `Open` runs the `mcpauth` migrations (recorded as `mcpauth/NNN_*.sql`) before the app's: `003_mcpauth_switch.sql` copies DCR clients into `auth_clients`, then drops the old OAuth tables.
  - `Open` refuses, before migrating, a database recording a migration of either set this binary does not embed (`ErrUnknownMigration`); such a file is never deleted.
- `internal/tools`: MCP server, its `instructions` for client models, and twelve contact tools. `endListenWhenDraining` ends `subscriptions/listen` streams when `Deps.Draining` closes (the stateless handler answers GET with 405, so these are its only long-lived streams); `callContext` cancels a tool call when its HTTP request ends (shutdown or client gone), which go-sdk does not do. `list_contacts` `group` filter scans `connections.list` pages (no Google group filter exists) behind its own `g1.` page token. `runTool` recovers a panicking tool call into `internal error`, logged at error with its stack, never the panic value. `handle` recovers a panic after it (call log, metrics, error mapping) the same way; a panic in that recovery's own log line is dropped.
- `internal/web`: HTTP mux (MCP on every method, so the bearer challenge answers any of them; OAuth via `AuthServer`), `GET /` redirect to `--site-url` (required by `serve`; `New` panics without it), `GET /.well-known/openai-apps-challenge` (only with `--openai-apps-challenge`), metrics basic auth. Renders no page.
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

Other `make` targets: `build` (compiles every package, then writes `dist/google-contacts-mcp` stamped with `git describe`; `VERSION=` overrides), `coverage` (writes `cover.out`, `cover.html`), `watch-test`, `tools`, `lint-fix`, `mcpauth-source`, `audit`, `outdated`, `weight`.

## CI and automation

- `.github/workflows/test.yml`: push to `main` and PRs; matrix Go `go.mod` + `stable`; runs `make build`, `make test`, `make coverage`, uploads to Codecov on `stable`.
- `.github/workflows/site.yml`: push to `main` and PRs touching `site/**`, the workflow or `internal/tools/*.go` (the gate compares the site's tool list with them); Node from `site/package.json` engines; runs the site gates in `site/` (`npm ci`, `check`, `build`, `test`, `verify`; the gate's tests read `dist/`, so `build` comes first), telemetry off.
- `.github/workflows/lint.yml`: push to `main`, PRs, weekly cron, manual; `golangci-lint-action` with `.golangci.yml` on Go `stable`. Linter version not pinned.
- `.github/workflows/security.yml`: push to `main`, PRs, weekly cron, manual; Bearer, CodeQL, two Trivy jobs (ignore list in `.trivyignore`, empty). `govulncheck` job commented out.
- `.github/workflows/release.yml`: manual dispatch with a `semver` input (owner only); runs `make test`, tags, creates a GitHub release. Publishes no binary and no Docker image.
- `.github/workflows/dependabot-automerge.yaml`: auto-merge (squash) of Dependabot `github_actions` PRs only.
- `.github/dependabot.yml`: monthly updates of GitHub Actions, Go modules and npm (`site/`). npm patch updates and TypeScript major updates are ignored (`astro check` refuses TypeScript 7; the site pins `^6.0.3`); `astro` and `@astrojs/*` move together in one PR.

## Shared package rule

- Edit `internal/mcpauth` only in this repository: a copy is replaced wholesale at each copy.
- `SOURCE` holds `commit` and `tree`. Only `tree` is checked (`TestTreeMatchesSource`). In GC, `commit` is the base the edit sits on (informational, outside the hash); a copy gets GC's HEAD.
- Hidden files (`.DS_Store`) are neither hashed nor copied.
- Copy by hand, once per target. The commands run on GNU and BSD/macOS. Targets: trakt-mcp (`internal/mcpauth`, prefix `github.com/samber/trakt-mcp/internal/mcpauth`) and car-mcp (`tesla/internal/mcpauth`, prefix `github.com/samber/car-mcp/tesla/internal/mcpauth`).
  1. In GC: edit `internal/mcpauth`, run `make mcpauth-source`, run the gates, commit the edit and `SOURCE` together.
  2. In the target module root, replace the directory with GC's, hidden files excluded. Copy only a committed package: `git -C "$GC" status --porcelain -- internal/mcpauth` must print nothing, or `SOURCE` does not match the copied tree.
     ```sh
     GC=/path/to/google-contacts-mcp
     DST=internal/mcpauth                                  # car-mcp: tesla/internal/mcpauth
     if [ -n "$(git -C "$GC" status --porcelain -- internal/mcpauth)" ]; then
       echo "GC internal/mcpauth has uncommitted changes: commit them first" >&2
     else
       rm -rf "$DST" && mkdir -p "$(dirname "$DST")" && cp -R "$GC/internal/mcpauth" "$DST"
       find "$DST" -mindepth 1 -name '.*' -prune -exec rm -rf {} +
     fi
     ```
  3. Rewrite the import prefix in every file of the copy:
     ```sh
     OLD=github.com/samber/google-contacts-mcp/internal/mcpauth \
     NEW=github.com/samber/trakt-mcp/internal/mcpauth \
     find "$DST" -type f -exec perl -pi -e 's/\Q$ENV{OLD}\E/$ENV{NEW}/g' {} +
     ```
  4. Set the `commit` line of the copy's `SOURCE` to GC's HEAD; keep the `tree` line:
     ```sh
     perl -pi -e "s/^commit .*/commit $(git -C "$GC" rev-parse HEAD)/" "$DST/SOURCE"
     ```
  5. Run `go mod tidy` if the package gained a dependency, then the target's gates. `TestTreeMatchesSource` passes only on an untouched copy: never edit the copy after step 4.

## Domain jargon

- **OAuth jargon** (CIMD, DCR, `private_key_jwt`, PKCE, RFC 9207 `iss`, RFC 8707 `resource`, RFC 9728, refresh grace window): the shared standard, defined in `internal/mcpauth/README.md`.
  - GC values: scope `contacts`, refresh tokens 180 days, DCR behind `--enable-dcr`, upstream callback `/oauth/google/callback`.
- **Upstream**: the app's sign-in behind `mcpauth` (`Start`, `Finish`); here `internal/googleauth`.
- **Nonce**: OpenID Connect value sent to Google at `Start`; `Finish` refuses an ID token not carrying it back.
- **PKCE toward Google**: S256, the verifier kept in the pending sign-in's app data until `Finish`.
- **People API `resourceName`**: contact id (`people/c123`); groups are `contactGroups/abc`. Tools accept only these two shapes.
- **CONTACT source etag**: etag of person's `CONTACT` source; updates must send current one, stale etag = `failedPrecondition`.
- **Testing mode**: unverified Google app; max 100 test users, Google refresh tokens expire 7 days after consent.
- **Network volume**: the SQLite file may sit on a mounted network filesystem, so journal mode is DELETE, not WAL. No replication or backup ships with the project.

## Conventions

- Never log contact data, tool arguments or results above `debug`. Never log tokens, codes, secrets or Google response bodies.
  - A type holding a secret shows `[redacted]` in its `String`, `GoString` and `LogValue` (`config.Config`, `google.UpstreamConfig`), tested with `%v`, `%+v`, `%#v` and slog. `config.Config` prints only the count of its positional arguments: one can be an e-mail address.
- No magic numbers or strings inline: named constants, each with one-line "why" comment.
- Never ignore error. Structured `slog` logging.
- User deletion runs `deleteChildRows` (`internal/store/users.go`): the explicit `deleteUserChildren` list, then `mcpauth` `DeleteUserRows`, in one transaction. Add every new per-user table to the list.
- Never hold a store transaction across a call into `mcpauth`: both share the single SQLite connection, so it deadlocks. `DeleteUserRows` takes the caller's transaction by design.
- Every tool needs a `title` and explicit `readOnlyHint`, `destructiveHint`, `openWorldHint`: Claude's and OpenAI's directories reject tools without them (`TestToolAnnotations`).
- Flags must stay in sync with the configuration table in `docs/self-hosting.md`.
- Metrics and their label values (the `mcpauth` sets included) must stay in sync with the metrics table in `docs/self-hosting.md`.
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
- Shared auth spec: `docs/superpowers/specs/2026-12-02-shared-mcp-auth-design.md`; package reference: `internal/mcpauth/README.md`
- Roadmap: GitHub issues labelled `enhancement`
