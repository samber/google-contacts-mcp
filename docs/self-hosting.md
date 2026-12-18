# Self-hosting

Run your own `google-contacts-mcp` instance: one Go binary, one SQLite file, exactly one process. For what the server does and how to use it, see the [README](../README.md).

## Quick start (local)

You need Go 1.26 or newer and a Google OAuth client (see [Google Cloud setup](#google-cloud-setup); for local use, add `http://localhost:8080/oauth/google/callback` as an authorized redirect URI).

```sh
go install github.com/samber/google-contacts-mcp/cmd/google-contacts-mcp@latest

# Generate an encryption key for the Google tokens stored in the database.
export ENCRYPTION_KEYS="$(google-contacts-mcp genkey)"
export GOOGLE_CLIENT_SECRET="<your Google client secret>"

google-contacts-mcp serve \
  --base-url http://localhost:8080 \
  --site-url http://localhost:4321 \
  --google-client-id "<your Google client id>.apps.googleusercontent.com"
```

The server listens on `127.0.0.1:8080`, stores its database in `./data/google-contacts-mcp.db`, and serves the MCP endpoint at `http://localhost:8080/mcp`. The server renders no web page: `GET /` redirects to `--site-url`. To check it is running, open `http://localhost:8080/.well-known/oauth-authorization-server`, which returns JSON.

Plain `http` is accepted only for `localhost` and `127.0.0.1`. Claude and ChatGPT connect from their own cloud, so they cannot reach a server on your laptop: to try them, expose the server through an HTTPS tunnel and use the tunnel URL as `--base-url`, or deploy it on a server with a public HTTPS address.

No prebuilt binary or Docker image is published today: build with `go install`, `go build ./cmd/google-contacts-mcp` (`CGO_ENABLED=0` works) or `make build`.

**Version.** `google-contacts-mcp version` prints the build's version, and every call to Google sends it in the User-Agent (`google-contacts-mcp/<version>`). `make build` writes `dist/google-contacts-mcp` stamped with `git describe --tags --always --dirty`; override it with `make build VERSION=v1.2.3`. With plain `go build`, stamp it yourself: `go build -ldflags "-X main.version=v1.2.3" ./cmd/google-contacts-mcp`. An unstamped binary reports the module version Go recorded: `go install ...@v1.2.3` gives `v1.2.3`, and a plain `go build` in a git checkout gives the pseudo-version Go 1.24 and later record (`v0.0.0-<date>-<commit>`, or one based on the last tag, with `+dirty` for uncommitted changes). Only when Go recorded no module version does it report the first 12 characters of the git commit (with `-dirty`), else `dev`.

## Commands

| Command                                   | Purpose                                                                   |
| ----------------------------------------- | ------------------------------------------------------------------------- |
| `serve` (default)                         | Runs the server.                                                          |
| `genkey`                                  | Prints a new encryption key entry (`keyid:base64`) for `ENCRYPTION_KEYS`. |
| `rekey`                                   | Re-encrypts every stored Google token with the active (first) key.        |
| `disconnect <email or Google account id>` | Revokes the user's grant at Google and deletes every row about them.      |
| `version`                                 | Prints the version.                                                       |

Flags come before positional arguments, for example `google-contacts-mcp disconnect --db-path /data/db.sqlite alice@example.com`.

## Deploys and shutdown

- Stop the old instance before you start the new one. Rate limits and token refreshes are coordinated inside one process only, so two processes on one database would each grant users a full budget and refresh their Google tokens on their own. Most PaaS hosts overlap old and new instances during a deploy by default; switch that off (stop-then-start, or a single-instance deploy strategy).
- Give the process a kill grace period longer than 1 minute after `SIGTERM`: on `SIGTERM` or `SIGINT` the server stops within 1 minute. It stops accepting connections, its background jobs stop taking new work, and it ends the open MCP notification streams (`subscriptions/listen`; clients reopen them on the next instance) at once. From then on no Google token refresh starts: a tool call that needs one fails with a retry-later error. Requests in flight run to their end. A token refresh already running began before the signal and ends within 30 s, inside the drain. After 55 s the server cancels the requests still running and waits up to 5 s for them to return. The jobs then end, the server waits for any token refresh still running, writes the batched last-use dates and closes the database. The process exits with status 0 after a clean stop, and 1 when it had to cancel requests. A second `SIGTERM` or `SIGINT` during the stop ends the process at once, without the steps left. A shorter grace (Fly.io defaults to 5 s, Cloud Run to 10 s) can cut a tool call short and lose those dates, which the 180-day inactivity purge reads.
- `serve`, `rekey` and `disconnect` refuse to open a database that records a migration the binary does not embed, with an error naming the file: an older binary does not run on a database a newer one migrated. Run the newer build again or restore a backup made with the older one; never delete the file.
- **Upgrading to the shared authorization server** (the first release after v1.0.0). Back up the database first: the first start migrates it one way (`003_mcpauth_switch.sql`), and the previous binary refuses the migrated file. Then expect:
  - One reconnect. The migration keeps the users, their Google tokens and the clients registered through DCR, and drops every token issued to assistants, every sign-in in progress and the cached client documents. Every user then re-authorizes their assistant once (consent page, then Google). If your `--base-url` was already an origin, nobody removes or re-adds a connector.
  - `serve` now requires `--site-url` (`SITE_URL`), the website `GET /` redirects to. Without it, `serve` fails at startup.
  - A `--base-url` with a path was accepted before and now fails at startup. Give the origin alone, such as `https://contacts.example.com`. Moving to an origin changes 2 URLs. The Google redirect URI is `<base-url>/oauth/google/callback`: register the new one on your OAuth client in the Google Cloud console. The MCP URL is `<base-url>/mcp`: every user must update the connector URL in their assistant.
  - Metrics are prefixed `google_contacts_mcp_` instead of `gcmcp_`: update dashboards and alerts. `oauth_client_auth_total`, `oauth_key_set_fetches_total` and `oauth_documents_refused_total` are new (see [Metrics](#metrics)).
  - Authorization log messages start with `mcpauth:`, and Google sign-in ones with `googleauth:`, instead of `oauth:`: update alerts keyed on them.
  - The "Contacts access missing" page is now "Permission missing on Google" and offers an "Authorize on Google again" button.

## Configuration

Every flag can also be set with an environment variable of the same name, uppercased, with dashes replaced by underscores (`--db-path` becomes `DB_PATH`). There is no prefix. When both are set, the flag wins. The two secrets, `GOOGLE_CLIENT_SECRET` and `ENCRYPTION_KEYS`, can only be set in the environment, so they never appear in process listings.

| Flag                       | Environment variable     | Default                                                 | Purpose                                                                                                                                                                                  |
| -------------------------- | ------------------------ | ------------------------------------------------------- | ---------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `--base-url`               | `BASE_URL`               | required for `serve`                                    | Public HTTPS URL of the server, without a path. Also the OAuth issuer. `http` is accepted only for `localhost` and `127.0.0.1`.                                                          |
| `--listen`                 | `LISTEN`                 | `127.0.0.1:8080`, or `0.0.0.0:$PORT` when `PORT` is set | Listen address.                                                                                                                                                                          |
| `--db-path`                | `DB_PATH`                | `./data/google-contacts-mcp.db`                         | SQLite file. One server instance only; `rekey` and `disconnect` may run beside it. Rollback journal: a network volume works.                                                             |
| `--google-client-id`       | `GOOGLE_CLIENT_ID`       | required for `serve` and `disconnect`                   | Google OAuth client id.                                                                                                                                                                  |
| (environment only)         | `GOOGLE_CLIENT_SECRET`   | required for `serve` and `disconnect`                   | Google OAuth client secret.                                                                                                                                                              |
| (environment only)         | `ENCRYPTION_KEYS`        | required for `serve`, `rekey` and `disconnect`          | Comma-separated `keyid:base64` keys from `genkey`. The first one encrypts new data; the others still decrypt.                                                                            |
| `--allowed-domains`        | `ALLOWED_DOMAINS`        | empty (every account)                                   | Comma-separated domains allowed to connect, e.g. `acme.com,gmail.com`. See [Restricting who can connect](#restricting-who-can-connect).                                                  |
| `--enable-dcr`             | `ENABLE_DCR`             | `true`                                                  | Keep OAuth Dynamic Client Registration for clients that do not support Client ID Metadata Documents.                                                                                     |
| `--log-level`              | `LOG_LEVEL`              | `info`                                                  | `debug`, `info`, `warn` or `error`. `debug` writes tool arguments and results, which contain personal data, to the logs.                                                                 |
| `--metrics`                | `METRICS`                | `false`                                                 | Enable the Prometheus endpoint.                                                                                                                                                          |
| `--metrics-path`           | `METRICS_PATH`           | `/metrics`                                              | Metrics endpoint path.                                                                                                                                                                   |
| `--metrics-listen`         | `METRICS_LISTEN`         | main listener                                           | Optional separate address for metrics, e.g. `127.0.0.1:9090`.                                                                                                                            |
| `--metrics-user`           | `METRICS_USER`           | none                                                    | Basic-auth user, required with `--metrics`.                                                                                                                                              |
| `--metrics-password`       | `METRICS_PASSWORD`       | none                                                    | Basic-auth password, 16 characters or more. Required with `--metrics` unless `--metrics-password-file` is set.                                                                           |
| `--metrics-password-file`  | `METRICS_PASSWORD_FILE`  | none                                                    | File holding the basic-auth password. Safer than passing it on the command line. Cannot be combined with `--metrics-password`.                                                           |
| `--health-user`            | `HEALTH_USER`            | none                                                    | Basic-auth user of `GET /health`. With `--health-password`, turns the route on; without them the path is a 404.                                                                          |
| `--health-password`        | `HEALTH_PASSWORD`        | none                                                    | Basic-auth password of `GET /health`, 16 characters or more. Required with `--health-user`.                                                                                              |
| `--rate-limit-reads`       | `RATE_LIMIT_READS`       | `120`                                                   | Read tool calls per user per minute.                                                                                                                                                     |
| `--rate-limit-writes`      | `RATE_LIMIT_WRITES`      | `30`                                                    | Write tool calls per user per minute.                                                                                                                                                    |
| `--max-in-flight-requests` | `MAX_IN_FLIGHT_REQUESTS` | `1000`                                                  | MCP requests running at once across all users, `subscriptions/listen` streams included. A request over the cap gets `503` with `Retry-After`.                                            |
| `--site-url`               | `SITE_URL`               | required for `serve`                                    | Website URL. `GET /` redirects to it with a 302. Must be `https`, or `http` on `localhost`.                                                                                              |
| `--openai-apps-challenge`  | `OPENAI_APPS_CHALLENGE`  | none                                                    | OpenAI domain-verification token, served as plain text at `/.well-known/openai-apps-challenge`. Without it, that path answers 404. See [directory submissions](directory-submission.md). |

Required values per command:

- `serve`: `--base-url`, `--site-url`, `--db-path`, `--google-client-id`, `GOOGLE_CLIENT_SECRET`, `ENCRYPTION_KEYS`.
- `disconnect`: `--db-path`, `--google-client-id`, `GOOGLE_CLIENT_SECRET`, `ENCRYPTION_KEYS`. The client id and secret revoke the grant at Google.
- `rekey`: `--db-path`, `ENCRYPTION_KEYS`.

**Name collisions.** The unprefixed names can clash with variables your host or shell already sets. Check these before you deploy: `BASE_URL`, `LISTEN`, `DB_PATH`, `GOOGLE_CLIENT_ID`, `GOOGLE_CLIENT_SECRET`, `ENCRYPTION_KEYS`, `ALLOWED_DOMAINS`, `ENABLE_DCR`, `LOG_LEVEL`, `METRICS`, `METRICS_PATH`, `METRICS_LISTEN`, `METRICS_USER`, `METRICS_PASSWORD`, `METRICS_PASSWORD_FILE`, `HEALTH_USER`, `HEALTH_PASSWORD`, `RATE_LIMIT_READS`, `RATE_LIMIT_WRITES`, `MAX_IN_FLIGHT_REQUESTS`, `SITE_URL`, `OPENAI_APPS_CHALLENGE`, plus `PORT`.

### Restricting who can connect

With `--allowed-domains` empty, any Google account can connect. When it is set, an account passes for a listed domain `D` when either:

- Google reports the account as part of Google Workspace domain `D` (the `hd` claim in Google's ID token), or
- the account has no Workspace domain, its e-mail address ends in `@D`, and `D` is `gmail.com` or `googlemail.com`.

Listing a non-Google domain therefore admits only Workspace accounts of that domain. A personal Google account created with an `@acme.com` address is refused even when `acme.com` is listed, because anyone can create such an account without owning the domain. Refused users see an explicit refusal page.

### Health

With `--health-user` and `--health-password`, `GET /health` (and `HEAD`) answers on the main listener behind Basic auth, for an uptime monitor. It takes the database write lock, reads the schema and releases it without writing, so a locked file is reported instead of hidden. It answers `200 {"status":"ok","database":"ok"}`, or `503 {"status":"unavailable","database":"<state>"}` with one of:

- `locked`: another writer (the `rekey` command, a stale lock on a network volume) held the lock past the 5 s busy timeout.
- `timeout`: the probe did not finish in 7 s, for example because the volume hangs.
- `error`: any other database failure. Details are in the logs, never in the answer.

A missing or wrong credential gets a 401. Without the two flags the path is a 404. Use a password different from the metrics one: the monitor's credential can then read nothing but this answer. The route counts against `--max-in-flight-requests` like any other request on the main listener.

### Metrics

With `--metrics`, the endpoint serves these metrics, all prefixed `google_contacts_mcp_`. No label carries a user or client identifier. The database gauges are aggregate counts: they never expose a row, a name or an id. The `config_*` gauges hold the numeric and on/off settings of the running instance, set once at start; secrets, URLs, domains and names are never exposed, and the in-flight cap has its own gauge, `requests_in_flight_max`.

| Metric                                | Labels and values                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                     |
| ------------------------------------- | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `tool_calls_total`                    | `tool`; `status`: `ok`, `error`, `rate_limited`.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                      |
| `tool_call_duration_seconds`          | `tool` (histogram).                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                   |
| `google_calls_total`                  | `method`; `code`: the People API HTTP status, `0` without a response.                                                                                                                                                                                                                                                                                                                                                                                                                                                                 |
| `google_call_duration_seconds`        | `method` (histogram).                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                 |
| `rate_limited_total`                  | `kind`: `read`, `write`, `google`.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                    |
| `connected_users`                     | Gauge: users who connected their Google account. Read from the database every minute. No label.                                                                                                                                                                                                                                                                                                                                                                                                                                       |
| `connections`                         | Gauge: (user, MCP client) pairs holding a live refresh token. Read every minute. No label.                                                                                                                                                                                                                                                                                                                                                                                                                                            |
| `mcp_clients`                         | Gauge: MCP clients the authorization server knows. `source`: `cimd` (Client ID Metadata Document), `dcr` (Dynamic Client Registration). Read every minute.                                                                                                                                                                                                                                                                                                                                                                            |
| `active_users`                        | Gauge: users last seen within the window. `window`: `1h`, `24h`. Read every minute, so it lags by up to a minute more (`last_seen_at` is flushed once a minute).                                                                                                                                                                                                                                                                                                                                                                      |
| `config_rate_limit_reads_per_minute`  | Gauge: the configured `--rate-limit-reads`.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                           |
| `config_rate_limit_writes_per_minute` | Gauge: the configured `--rate-limit-writes`.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                          |
| `config_dcr_enabled`                  | Gauge: `1` when `--enable-dcr` is on, else `0`.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                       |
| `config_allowed_domains`              | Gauge: how many domains `--allowed-domains` lists; `0` means every domain may connect.                                                                                                                                                                                                                                                                                                                                                                                                                                                |
| `oauth_grants_total`                  | `kind`: `authorization_code` (code exchange), `refresh_token` (refresh). One per token response to an assistant.                                                                                                                                                                                                                                                                                                                                                                                                                      |
| `oauth_client_auth_total`             | `result`: `ok`; `invalid` (unknown client, malformed or unverifiable assertion, a client secret sent); `downgrade` (a `private_key_jwt` client without an assertion, or a public client with one); `bad_alg`; `lifetime` (assertion expired, too long or not yet valid); `jti_reused`; `keys_unavailable` (the client's key set cannot be fetched); `document_unusable` (a CIMD client holding tokens while its document is refused or unreachable: the request answers 500 so the client keeps its tokens); `error` (store failure). |
| `oauth_key_set_fetches_total`         | `result`: `ok`, `error`, `stale` (served from cache after a failed fetch), `refetch_throttled` (a refetch for an unknown key id within a minute of the last one).                                                                                                                                                                                                                                                                                                                                                                     |
| `oauth_documents_refused_total`       | `reason`: `status_400`, `status_404`, `status_410`, `invalid_json`, `invalid_metadata`, `client_id_mismatch`, `auth_method`, `invalid_keys`, `content_type`, `too_large`, `redirect`, `forbidden_address`.                                                                                                                                                                                                                                                                                                                            |
| `requests_in_flight`                  | Gauge: MCP requests running now, `subscriptions/listen` streams included. No label.                                                                                                                                                                                                                                                                                                                                                                                                                                                   |
| `requests_in_flight_max`              | Gauge: the configured `--max-in-flight-requests`, so saturation is `requests_in_flight / requests_in_flight_max`. No label.                                                                                                                                                                                                                                                                                                                                                                                                           |
| `requests_refused_total`              | Counter: MCP requests answered `503` by `--max-in-flight-requests`. No label.                                                                                                                                                                                                                                                                                                                                                                                                                                                         |
| `health_checks_total`                 | Counter: requests to the health endpoint (only when --health-user is set). `result`: `ok`, `locked` (another writer held the database lock past the 5 s busy timeout), `timeout` (the probe did not finish in 7 s), `error` (any other database failure), `unauthorized` (missing or wrong credentials).                                                                                                                                                                                                                              |
| `job_runs_total`                      | `task`: `flush`, `cleanup`, `purge`, `census`; `result`: `ok`, `error`. A run canceled by shutdown is not counted.                                                                                                                                                                                                                                                                                                                                                                                                                    |
| `purged_total`                        | `kind`: `user`, `client`. Rows removed by the inactivity purge.                                                                                                                                                                                                                                                                                                                                                                                                                                                                       |
| `google_token_refreshes_total`        | `result`: `ok`, `revoked` (Google rejected the grant), `error`, `shutting_down`.                                                                                                                                                                                                                                                                                                                                                                                                                                                      |
| `batch_items_total`                   | `tool`: `get_contacts`, `create_contacts`, `delete_contacts`; `status`: `found`, `created`, `deleted`, `not_found`, `error`.                                                                                                                                                                                                                                                                                                                                                                                                          |

## Google Cloud setup

You need a Google Cloud project with an OAuth client. This takes about 15 minutes.

1. In the [Google Cloud console](https://console.cloud.google.com), create a project, for example `google-contacts-mcp`.
2. Open **APIs & Services > Library**, search for **Google People API** and enable it.
3. Open **Google Auth Platform** (formerly the OAuth consent screen) and configure it:
   - **Branding:** app name, support e-mail, and the links to your home page and privacy policy. The server serves neither: host them on your own website, on a domain you add to the authorized domains. The `site/` directory holds the Astro site used by the hosted instance, which you can adapt.
   - **Audience:** choose **External**, so any Google account can connect, or **Internal** to limit it to your Workspace organization.
   - **Data access:** add exactly three scopes: `openid`, `.../auth/userinfo.email` (shown as `email`) and `https://www.googleapis.com/auth/contacts`.
4. Open **Clients**, create an OAuth client of type **Web application**, and add the authorized redirect URI `https://<host>/oauth/google/callback`. Copy the client id and secret into `--google-client-id` and `GOOGLE_CLIENT_SECRET`.

**Testing mode versus a verified app.** A new External app starts in Testing mode. Only the test users you list under **Audience** can connect, at most 100 of them, and Google expires their grant 7 days after consent: each user must reconnect every week. To lift both limits, publish the app and submit it for verification. The contacts scope is sensitive, not restricted, so verification needs no security assessment. Google checks that your home page and privacy policy live on your verified domain (see [Website](#website)).

Users not on the test list see Google's own refusal, then this server's "Access declined" page.

**Restricting accounts.** To accept only your company, either choose the Internal audience in Google, or set `--allowed-domains` (see [Restricting who can connect](#restricting-who-can-connect)).

**Rotating the Google client secret.** In **Clients**, add a second secret to the client. Set it in `GOOGLE_CLIENT_SECRET`, restart the server, check that a new connection works, then disable and delete the old secret.

**Rotating the encryption key.**

1. Run `google-contacts-mcp genkey` and put the new entry first in `ENCRYPTION_KEYS`, keeping the old one after it: `ENCRYPTION_KEYS="<new>,<old>"`.
2. Restart the server.
3. Run `google-contacts-mcp rekey` against the live database. It re-encrypts every Google token with the new key.
4. Keep the old key listed for 180 days. The tokens the server issues to assistants are signed with a secret derived from the keys, so removing the old key early forces users who have not used their assistant since the rotation to reconnect.

## What the server stores

- The Google account id and e-mail address, the date the user connected and the date of their last use.
- The Google access and refresh tokens, encrypted with AES-256-GCM.
- Signatures of the tokens issued to assistants, and the assistants' client registrations.
- Sign-ins in progress. They expire after 10 minutes and are deleted within the hour.

The server never stores contacts, contact groups, or the arguments and results of tool calls: every tool call reads or writes Google Contacts live.

**Erasing a user.** A user disconnects the connector in their assistant and removes the application from [their Google Account's third-party connections](https://myaccount.google.com/permissions). The server deletes their rows on their next failed Google call, or after 180 days without use (daily purge). Run `google-contacts-mcp disconnect` to delete at once. Clients unused for 180 days, or never used within 24 hours of registering, are purged too.

The database lives on your volume, so your backups hold this data until they expire.

## Website

`GET /` redirects to `--site-url`, which `serve` requires. The `site/` directory holds the Astro site of the hosted instance (landing page, privacy policy, terms), which you can adapt. Publish your own privacy policy: it must match what the server stores (see [What the server stores](#what-the-server-stores)), and Google's verification looks for it and for your home page on your verified domain.

Once the server runs, connect your assistant as described in [Connect Claude and ChatGPT](../README.md#1-connect-claude-and-chatgpt).
