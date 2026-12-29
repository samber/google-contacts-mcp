# google-contacts-mcp

## Purpose

- Remote, multi-tenant MCP server exposing user's Google Contacts to Claude and ChatGPT.
- OAuth 2.1 authorization server toward MCP clients (shared package `internal/mcpauth`, ory/fosite); confidential OAuth client toward Google (People API v1).
- One Go binary, one SQLite file, exactly one instance. Contact data never touches disk.
- Module `github.com/samber/google-contacts-mcp`, binary `google-contacts-mcp`, `go 1.26` in `go.mod`, `CGO_ENABLED=0`.

## Package map

- `cmd/google-contacts-mcp`: subcommands `serve`, `genkey`, `rekey`, `disconnect`, `version`, listed once in `allCommands` (unknown-command message; a test checks `config.Usage` names each); wiring in `serve.go` (`authConfig`, `newApp`). `version.go`: `main.version` from `-ldflags`, else the build info (module version, then the VCS revision), else `dev`; `userAgent()` (`google-contacts-mcp/<version>`) goes on every Google call. Shutdown (`shutdown.go`, `shutdownTimeout` 1 minute in total): the jobs stop taking new work at the signal, `subscriptions/listen` streams end at once and no new Google token refresh starts (both on `draining`: `tools.Deps.Draining`, `google.UpstreamConfig.Draining`), other requests run to their end; at the drain deadline (1 minute minus `shutdownReserve`, 5 s) the ones still running are canceled and their handlers awaited (`inFlight`); then the jobs and the running refreshes end (`waitRefreshes`) and the store closes, within the same minute. No refresh starts after the signal, so its 30 s bound ends every refresh before the drain deadline. `signalContext` restores the default signal handling at the first signal: a second one exits at once. A stop that cancels requests at that deadline makes `serve` exit non-zero, as a start or serve failure does. `TestConformanceGC` runs the shared suite against that wiring, Google faked.
- `internal/brand`: the site's `tokens.css`, `favicon.svg` and Schibsted Grotesk font (OFL), embedded for the authorization pages; `Branding(siteURL)` returns them. Tests keep the copies byte-identical to `site/`.
- `internal/config`: flags plus env vars named after the flags, per-command required values. `Usage` lists the subcommands (`commandsUsage`), the flags and the env-only secrets.
- `internal/contacts`: contact model, People API mapping, enrich/merge rules, typed errors.
- `internal/crypto`: rotatable AES-256-GCM keyring (`keyid:base64`).
- `internal/google`: Google OAuth exchange, per-user token source, People API client. Once `UpstreamConfig.Draining` closes, no token refresh starts (`ErrShuttingDown`, worded as Google unreachable); `Upstream.Wait` waits for the running refreshes. `UserAgentTransport` sets the User-Agent of every Google call, overriding the People client library's own. Every Google client refuses redirects (`NoRedirect`): a 3xx fails like any non-2xx answer, so the bearer or client secret never reaches another host.
- `internal/googleauth`: Google sign-in behind `mcpauth` (`mcpauth.Upstream`): redirect with PKCE and nonce; ID token, contacts scope and `--allowed-domains` checks; user and Google token save.
  - Missing Contacts permission shows `pageContactsMissing` (permission in `<strong>`) with a button to `Pending.AuthorizeURL()`, which replays the client's authorize request so the user reaches Google's consent page again. `page.Message` is `template.HTML`: constants only, never request or Google data.
  - Refusals render `templates/google_error.html` in the shared layout (`PageTemplates`, `UsePages`).
  - `googletest/`: fake Google (authorization page, token endpoint, signed ID tokens, contact groups) for tests only.
- `internal/jobs`: per-minute flush of batched `last_seen_at` (`TouchUser` only writes memory; `Store.Close` flushes too) followed by the census (`Store.Census`, aggregate counts only, handed to the `Recorder`), hourly `mcpauth` expired-row cleanup, daily 180-day inactive-user purge (guarded against reconnects), `mcpauth` purge of clients unused 180 days or never used after 24 h.
- `internal/limits`: per-user read/write token buckets, per-user write lock.
- `internal/mcpauth`: OAuth authorization server package: metadata, CIMD, DCR, consent, upstream callback, token, revoke, bearer verifier, per-user client list and revoke for app dashboards (`UserClients`, `RevokeUserClient`). `internal/mcpauth` is one package kept identical in the 5 MCP repos (clevercloud-mcp, google-contacts-mcp, trakt-mcp, whatsapp-mcp, car-mcp `tesla/`), except `assets/pages.css` (the styles of each app's own pages): change all five copies or none, and keep go-sdk on one version. Shared surface: `Config.OnGrantEnded` (`GrantEndedFunc`: told once a user holds no live token of a client, after revoke, refresh reuse or expiry sweep; nil does nothing), `HoldsLiveTokenTx`, `Pending.ClientID()`, `mcpauth.ClientID(ctx)`, `Pending.AuthorizeURL()`, `RenderPageWithScript` (one fixed inline script allowed by its SHA-256 hash plus `connect-src 'self'`; never build the script from request data). Reference: `internal/mcpauth/README.md`.
- `internal/obs`: Prometheus metrics, per-call tool logging. `stats.go`: census gauges (`connected_users`, `connections`, `mcp_clients{source}`, `active_users{window}`) and `RegisterConfig`, one `config_<setting>` gauge per numeric or on/off setting, wired by `configSettings` in `cmd/google-contacts-mcp/configmetrics.go` (`TestConfigSettingsDocumented` pins the table rows). `Metrics` also counts in-flight requests, job runs, purged rows, Google token refreshes and batch items. `Metrics.Auth()` maps `mcpauth.Metrics`; every metric and label value is listed in `docs/self-hosting.md`.
- `internal/store`: SQLite store, embedded migrations, users and encrypted Google tokens. `AuthStore` opens the `mcpauth` store on the same database.
  - `Open` runs the `mcpauth` migrations (recorded as `mcpauth/NNN_*.sql`) before the app's: `003_mcpauth_switch.sql` copies DCR clients into `auth_clients`, then drops the old OAuth tables.
  - `Open` refuses, before migrating, a database recording a migration of either set this binary does not embed (`ErrUnknownMigration`); such a file is never deleted.
- `internal/tools`: MCP server, its `instructions` for client models, and twelve contact tools. `limitInFlight` (`inflight.go`) wraps the `/mcp` handler outermost: over `--max-in-flight-requests` (1000) running requests, 503 with `Retry-After`; listen streams count. Metrics `requests_in_flight`, `requests_in_flight_max`, `requests_refused_total`. `refuseBatches` (`refuse_batches.go`) sits inside the bearer check and outside go-sdk: a POST whose first non-whitespace byte is `[` gets 400 (go-sdk refuses batches only when `MCP-Protocol-Version` is sent); metric `batch_requests_refused_total`. `maxRequestBodyBytes` (1 MiB) is go-sdk's `MaxRequestBodyBytes`. `limitStreams` (`streams.go`), a receiving middleware on `subscriptions/listen`: `--max-in-flight-streams` (100, below the request cap), `maxStreamsPerUser` (5) and `--max-stream-lifetime` (1h, ended by canceling the call context like `endListenWhenDraining`). Metrics `streams_in_flight`, `streams_refused_total{reason}`, `streams_expired_total`; a refusal logs `stream refused` with `reason` and the user id. `endListenWhenDraining` ends `subscriptions/listen` streams when `Deps.Draining` closes (the stateless handler answers GET with 405, so these are its only long-lived streams); `callContext` cancels a tool call when its HTTP request ends (shutdown or client gone), which go-sdk does not do. `list_contacts` `group` filter scans `connections.list` pages (no Google group filter exists) behind its own `g1.` page token. `runTool` recovers a panicking tool call into `internal error`, logged at error with its stack, never the panic value. `handle` recovers a panic after it (call log, metrics, error mapping) the same way; a panic in that recovery's own log line is dropped.
  - `bounds.go`: every array argument has a `maxItems` (50 `groups`, 100 `emails`, `phones`, `websites`, `addresses`, 1000 `add` and 1000 `remove` of `modify_contact_group_members`), applied to the input schema (`inputSchema`, `applySchemaBounds`, also on the items of `create_contacts`) and checked again in the handler (`checkArrayLens`) before any loop or Google call; one oversized `create_contacts` item refuses the whole call. De-duplication of groups and merged values uses maps (linear). A call the schema refuses never reaches `handle`, so `logRejectedInput` logs it (`tool input rejected`, tool and class only). Change a bound in `bounds.go` only, and keep the tool descriptions and `README.md` in step.
  - `batch.go`: `get_contacts`, `create_contacts`, `delete_contacts` take up to `maxBatchItems` (100) and answer one `BatchItem` per input (`index`, `status`, `contact` or `error`) plus a summary; the schema bounds come from `batchSchema`. Each makes one People API batch call (`BatchGet`, `BatchCreate`, `BatchDelete`).
  - `delete_contacts` calls `BatchDelete`, which falls back to single deletes only when Google rejects the whole batch with 404 or 400; any other failure fails the call.
  - `BatchCreate` maps `createdPeople[i]` to input `i`: Google's reference states no order. A create is never retried or replayed as single creates, because the batch may have been applied.
- `internal/web`: HTTP mux (MCP on every method, so the bearer challenge answers any of them; OAuth via `AuthServer`), `GET /` redirect to `--site-url` (required by `serve`; `New` panics without it), `GET /.well-known/openai-apps-challenge` (only with `--openai-apps-challenge`), metrics basic auth. Renders no page.
- `plugin/openai/`: ChatGPT/Codex plugin package (`.agent-plugin/plugin.json`, `.mcp.json`); `make plugin-openai` stages it with the shared `plugin/assets/icon.png` and zips it into `dist/`. `internal/tools/plugin_test.go` checks that the manifest names `.mcp.json`, that `.mcp.json` holds only `mcpServers` (`TestOpenAIPluginPackage`) and that the icon is a copy of `site/public/web-app-manifest-512x512.png` (`TestOpenAIPluginIconMatchesSiteIcon`). Submission steps for it and for the Claude connector: `docs/directory-submission.md`.
- `plugin/claude/`: Claude directory plugin bundle (`.claude-plugin/plugin.json`, `.mcp.json`, a short `README.md` of 40+ words that the directory requires; the license is `"license": "MIT"` in `plugin.json`), MCP server only, no LICENSE or icon of its own. Raise `version` in `plugin.json` on every change to the folder: the directory publishes each new version from `main`. `TestClaudePluginPackage` pins its rules; run `claude plugin validate ./plugin/claude` too. Steps: `docs/directory-submission.md`.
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

Other `make` targets: `build` (compiles every package, then writes `dist/google-contacts-mcp` stamped with `git describe`; `VERSION=` overrides), `coverage` (writes `cover.out`, `cover.html`), `watch-test`, `tools`, `lint-fix`, `audit`, `outdated`, `weight`.

## CI and automation

- `.github/workflows/test.yml`: push to `main` and PRs; matrix Go `go.mod` + `stable`; runs `make build`, `make test`, `make coverage`, uploads to Codecov on `stable`.
- `.github/workflows/deploy.yml`: push to `main` or manual dispatch, original repository only (never forks); deploys to Clever Cloud with `clever-tools@latest` through `npx` (secrets `CLEVER_TOKEN` and `CLEVER_SECRET`, variable `CLEVER_APP_ID`).
- `.github/workflows/site.yml`: push to `main` and PRs touching `site/**`, the workflow or `internal/tools/*.go` (the gate compares the site's tool list with them); Node from `site/package.json` engines; runs the site gates in `site/` (`npm ci`, `check`, `build`, `test`, `verify`; the gate's tests read `dist/`, so `build` comes first), telemetry off.
- `.github/workflows/lint.yml`: push to `main`, PRs, weekly cron, manual; `golangci-lint-action` with `.golangci.yml` on Go `stable`. Linter version not pinned.
- `.github/workflows/security.yml`: push to `main`, PRs, weekly cron, manual; Bearer, CodeQL, two Trivy jobs (ignore list in `.trivyignore`, empty). `govulncheck` job commented out.
- `.github/workflows/release.yml`: manual dispatch with a `semver` input (owner only); runs `make test`, tags, creates a GitHub release. Publishes no binary and no Docker image.
- `.github/workflows/dependabot-automerge.yaml`: auto-merge (squash) of Dependabot `github_actions` PRs only.
- `.github/dependabot.yml`: monthly updates of GitHub Actions, Go modules and npm (`site/`). npm patch updates and TypeScript major updates are ignored (`astro check` refuses TypeScript 7; the site pins `^6.0.3`); `astro` and `@astrojs/*` move together in one PR.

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
- A log line that carries `user_id` also carries `user`, the human-readable label (the e-mail address of the Google account), added by `obs.UserLabeler` (`internal/obs/userlabel.go`) from an in-memory map the store keeps (`Store.UserLabel`, `internal/store/labels.go`); the lookup never touches the database, because a log line may be written while a transaction holds its single connection. Change what the label shows in `userLabel` only. Never put the label in a metric label or a tool result.
- No magic numbers or strings inline: named constants, each with one-line "why" comment.
- Never ignore error. Structured `slog` logging.
- User deletion runs `deleteChildRows` (`internal/store/users.go`): the explicit `deleteUserChildren` list, then `mcpauth` `DeleteUserRows`, in one transaction. Add every new per-user table to the list.
- Never hold a store transaction across a call into `mcpauth`: both share the single SQLite connection, so it deadlocks. `DeleteUserRows` takes the caller's transaction by design.
- Every tool needs a `title` and explicit `readOnlyHint`, `destructiveHint`, `openWorldHint`: Claude's and OpenAI's directories reject tools without them (`TestToolAnnotations`).
- Flags must stay in sync with the configuration table in `docs/self-hosting.md`.
- Metrics and their label values (the `mcpauth` sets included) must stay in sync with the metrics table in `docs/self-hosting.md`.
- Every new numeric or on/off flag gets a `config_*` gauge in `configSettings` (never a secret, URL or name). Database gauges are aggregate counts: never a per-user or per-client label.
- Every failure returned to a client is logged, with fixed labels only, never error text: a failed call on its `tool call` line (`error_class`, `google_status`; info for an expected outcome, warn for an unreachable upstream, error otherwise); a failure that the call survives (a failed item of a batch, a failed part of an answer) on a `tool item failed` line, logged where the failure is turned into the answer's text; every HTTP answer with a status of 400 or more on `http response failed` (`web.LogFailures`, `internal/web/failures.go`, kept identical in the 5 MCP repos, wrapped around every handler in `newHTTPServer`). Set the `class` where a `toolError` is built; one without a class is logged as `client_error`.
- A new MCP server also means a new entry in `MCP_SITES` (`site/src/data/mcps.ts`) of every other MCP repo: each site's footer links to all the others (rule in `site/CLAUDE.md`), and each README lists the others in its "See also" list above "Tools". Never ship a new server without those PRs.
- Conventional Commits.

## MCP tool design: batching

- Design tools around agent tasks, not API endpoints. Never mirror endpoints 1:1.
- Mutating tools take an array: `items` with `minItems: 1`. Single-item use is N=1. Never ship a unit tool next to its plural twin: overlapping tools degrade tool selection.
- Batch on the server. Never rely on the agent's parallel tool calls for throughput. Chunk to the upstream batch limit.
- Return one result per item: `index`, `status`, then `id` or an actionable error, plus a one-line summary ("48 created, 2 failed: items 7, 31"). Never claim atomicity unless tested.
- Destructive tools: set `destructiveHint: true` so the client asks the user to confirm, and use a lower cap.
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
