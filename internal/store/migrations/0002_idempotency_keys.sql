-- 0002: saved answers for POST /subscriptions retries.

-- POST /subscriptions with an Idempotency-Key header: the first request
-- holds the key and its answer is saved; a retry with the same key and body
-- gets that answer again. Keys are deleted after a day.
CREATE TABLE idempotency_keys (
    key          text    PRIMARY KEY CHECK (length(key) BETWEEN 1 AND 255),
    request_hash bytea   NOT NULL,       -- SHA-256 of the request body
    status       integer,                -- NULL while the request runs
    location     text,
    etag         text,
    body         bytea,
    created_at   timestamptz NOT NULL DEFAULT now(),
    CHECK ((status IS NULL) = (body IS NULL))
);

CREATE INDEX idempotency_keys_created ON idempotency_keys (created_at);
