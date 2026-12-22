-- One row. Every write increments seq first: that locks the row, so writes
-- happen one at a time, and nodes can tell that something changed (Phase 4b).
CREATE TABLE state (
    id  integer PRIMARY KEY CHECK (id = 1),
    seq bigint  NOT NULL
);
INSERT INTO state (id, seq) VALUES (1, 0);

CREATE TABLE configs (
    kind       text        NOT NULL CHECK (kind IN ('gateway', 'ratelimitd')),
    version    bigint      NOT NULL CHECK (version > 0),
    body       text        NOT NULL,
    sha256     text        NOT NULL,
    comment    text        NOT NULL,
    created_by text        NOT NULL,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    PRIMARY KEY (kind, version),
    UNIQUE (kind, sha256)
);

CREATE TABLE active (
    kind    text   PRIMARY KEY,
    version bigint NOT NULL,
    FOREIGN KEY (kind, version) REFERENCES configs (kind, version)
);

-- Hashes only: HMAC-SHA-256 with IV_KEY_PEPPER, which is never stored here.
CREATE TABLE api_keys (
    id         text        COLLATE "C" PRIMARY KEY, -- byte order, so paging is stable
    tenant     text        NOT NULL,
    hash       text        NOT NULL UNIQUE CHECK (hash ~ '^[0-9a-f]{64}$'),
    created_by text        NOT NULL,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    revoked_at timestamptz
);

CREATE TABLE audit_log (
    id     bigint      GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    at     timestamptz NOT NULL DEFAULT clock_timestamp(),
    actor  text        NOT NULL,
    action text        NOT NULL,
    target text        NOT NULL
);

CREATE FUNCTION append_only() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    RAISE EXCEPTION '% is append-only', TG_TABLE_NAME;
END $$;

CREATE TRIGGER append_only BEFORE UPDATE OR DELETE OR TRUNCATE ON audit_log
    FOR EACH STATEMENT EXECUTE FUNCTION append_only();
CREATE TRIGGER append_only BEFORE UPDATE OR DELETE OR TRUNCATE ON configs
    FOR EACH STATEMENT EXECUTE FUNCTION append_only();
