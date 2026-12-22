-- What each gateway and ratelimitd last reported. Not history: a poll
-- overwrites its row, doesn't move state.seq and isn't audited.
CREATE TABLE nodes (
    kind             text        NOT NULL,
    name             text        COLLATE "C" NOT NULL,
    version          bigint      NOT NULL, -- 0 = runs no config yet
    error            text        NOT NULL,
    restart_required text[]      NOT NULL,
    key_id           text        NOT NULL,
    last_seen        timestamptz NOT NULL,
    PRIMARY KEY (kind, name)
);
