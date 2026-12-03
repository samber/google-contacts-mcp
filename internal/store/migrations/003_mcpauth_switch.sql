-- Hands the OAuth state over to the shared authorization server (internal/mcpauth),
-- whose own migrations (mcpauth/*.sql) run before this file and create its auth_
-- tables. DCR registrations are copied, so an assistant keeps the client_id it
-- saved. Everything else is dropped: tokens (every user re-authorizes their
-- assistant once), sign-ins in progress, client assertion ids and the CIMD
-- cache (documents are fetched again). Users and their Google tokens stay.
--
-- The copy relies on auth_clients accepting this column list: an mcpauth
-- migration may never add a column it would leave without a value.

-- The auth columns are absent from a public client's metadata, so they become
-- 'none', '' and NULL, as mcpauth stores a public client.
INSERT INTO auth_clients (id, source, name, redirect_uris, token_endpoint_auth_method,
    signing_alg, jwks, jwks_uri, fetched_at, expires_at, last_used_at, created_at)
SELECT id, 'dcr',
    coalesce(json_extract(metadata, '$.name'), ''),
    coalesce(json_extract(metadata, '$.redirect_uris'), '[]'),
    coalesce(json_extract(metadata, '$.auth_method'), 'none'),
    coalesce(json_extract(metadata, '$.signing_alg'), ''),
    json_extract(metadata, '$.jwks'),
    coalesce(json_extract(metadata, '$.jwks_uri'), ''),
    NULL, NULL, last_used_at, created_at
FROM oauth_clients
WHERE kind = 'dcr';

DROP TABLE oauth_tokens;
DROP TABLE pending_authorizations;
DROP TABLE oauth_client_assertions;
DROP TABLE oauth_clients;
