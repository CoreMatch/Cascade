CREATE TABLE IF NOT EXISTS rw_arena_pending_bindings (
    attempt_id  VARCHAR(43)  NOT NULL PRIMARY KEY,
    core_uuid   VARCHAR(32)  NOT NULL,
    launch_id   VARCHAR(43)  NOT NULL,
    deployment  VARCHAR(64)  NOT NULL,
    game_uuid   VARCHAR(255) NOT NULL,
    game_name   VARCHAR(255) NOT NULL,
    decision    VARCHAR(16)  NOT NULL DEFAULT 'pending',
    expires_at  DATETIME(3)  NOT NULL,
    purge_at    DATETIME(3)  NOT NULL,
    created_at  DATETIME(3)  NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
    INDEX idx_rw_arena_pending_deployment (deployment),
    INDEX idx_rw_arena_pending_game_uuid (game_uuid),
    INDEX idx_rw_arena_pending_expires_at (expires_at),
    INDEX idx_rw_arena_pending_purge_at (purge_at)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci;
