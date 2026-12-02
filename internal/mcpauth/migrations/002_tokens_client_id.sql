-- Client authentication looks up whether a client holds tokens when its
-- document is refused; unauthenticated requests reach that lookup.
CREATE INDEX auth_tokens_client_id ON auth_tokens (client_id);
