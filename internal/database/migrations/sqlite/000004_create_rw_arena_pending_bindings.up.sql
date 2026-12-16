CREATE TABLE IF NOT EXISTS rw_arena_pending_bindings (
    attempt_id  TEXT     NOT NULL PRIMARY KEY,
    core_uuid   TEXT     NOT NULL,
    launch_id   TEXT     NOT NULL,
    deployment  TEXT     NOT NULL,
    game_uuid   TEXT     NOT NULL,
    game_name   TEXT     NOT NULL,
    decision    TEXT     NOT NULL DEFAULT 'pending',
    expires_at  DATETIME NOT NULL,
    purge_at    DATETIME NOT NULL,
    created_at  DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);

CREATE INDEX IF NOT EXISTS idx_rw_arena_pending_deployment ON rw_arena_pending_bindings(deployment);
CREATE INDEX IF NOT EXISTS idx_rw_arena_pending_game_uuid ON rw_arena_pending_bindings(game_uuid);
CREATE INDEX IF NOT EXISTS idx_rw_arena_pending_expires_at ON rw_arena_pending_bindings(expires_at);
CREATE INDEX IF NOT EXISTS idx_rw_arena_pending_purge_at ON rw_arena_pending_bindings(purge_at);
