-- Seen client_assertion ids (RFC 7523 jti), so a signed assertion works once.
-- expires_at is the assertion's own exp; the row is dropped once it passes.
CREATE TABLE oauth_client_assertions (
    jti        TEXT    PRIMARY KEY,
    expires_at INTEGER NOT NULL,
    created_at INTEGER NOT NULL DEFAULT (unixepoch())
) STRICT;

CREATE INDEX oauth_client_assertions_expires_at ON oauth_client_assertions (expires_at);
