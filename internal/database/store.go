package database

import "time"

// Store defines the database operations interface.
// All database implementations (SQLite, MySQL) must satisfy this interface.
type Store interface {
	// GetBindingByGameUUID looks up a player binding by game UUID.
	// Returns nil, nil if not found.
	GetBindingByGameUUID(gameUUID string) (*PlayerBinding, error)

	// GetBindingsByHAUUID returns all bindings linked to the given HA user UUID.
	// Returns an empty slice (not nil) if none found.
	GetBindingsByHAUUID(haUserUUID string) ([]PlayerBinding, error)

	// CreateProxyBinding creates or updates a proxy binding (CBH=0) for a guest player.
	CreateProxyBinding(gameUUID, playerName string) error

	// ClaimBinding marks a proxy binding as claimed (CBH=1) and links it to
	// an HA user. It wraps ErrBindingNotFound when no unclaimed binding
	// exists for the game UUID.
	ClaimBinding(gameUUID, haUserUUID string) error

	// GetRWArenaBinding returns the durable binding without tracing the lookup.
	GetRWArenaBinding(gameUUID string) (*PlayerBinding, error)

	// SubmitRWArenaBinding records a short-lived, account-scoped first-use
	// request. Repeating the exact attempt is idempotent.
	SubmitRWArenaBinding(attemptID, coreUUID, launchID, deployment, gameUUID, gameName string) error

	// ApplyRWArenaBindingDecision applies only the decision for the retained
	// attempt and returns its durable terminal state.
	ApplyRWArenaBindingDecision(attemptID, coreUUID, decision string) (string, error)

	// PurgeRWArenaBindings removes a bounded number of expired correlations.
	PurgeRWArenaBindings(limit int) (int64, error)

	// GetLang returns the language preference for a player binding.
	// Returns "en" if not found.
	GetLang(gameUUID string) (string, error)

	// SetLang updates the language preference for a player binding.
	SetLang(gameUUID, lang string) error

	// CleanupStaleProxyBindings deletes proxy bindings (CBH=0) whose
	// last_login is strictly older than 30 days (last_login < now-30d; a
	// binding exactly at the cutoff survives).
	CleanupStaleProxyBindings() (int64, error)

	// Close closes the underlying database connection.
	Close() error
}

// Player represents a game player record.
type Player struct {
	ID        int64     `gorm:"primaryKey;autoIncrement"`
	PlayerID  string    `gorm:"uniqueIndex;not null;size:255"`
	Name      string    `gorm:"not null;default:'';size:255"`
	CreatedAt time.Time `gorm:"not null;autoCreateTime"`
	UpdatedAt time.Time `gorm:"not null;autoUpdateTime"`
}

// TableName overrides the table name for Player.
func (Player) TableName() string { return "players" }

// PlayerBinding represents a mapping between a game UUID and an HA user UUID.
// CBH (Created By Human): 0 = proxy account (guest), 1 = claimed account (authenticated).
type PlayerBinding struct {
	ID         int64      `gorm:"primaryKey;autoIncrement"`
	GameUUID   string     `gorm:"uniqueIndex;not null;size:255"`
	HAUserUUID string     `gorm:"index;not null;default:'';size:255"`
	PlayerName string     `gorm:"not null;default:'';size:255"`
	Lang       string     `gorm:"not null;default:'en';size:10"`
	CBH        int        `gorm:"not null;default:0;index"`
	QuickAuth  bool       `gorm:"not null;default:true"`
	LastLogin  time.Time  `gorm:"not null;autoCreateTime"`
	ClaimedAt  *time.Time `gorm:"default:null"`
	CreatedAt  time.Time  `gorm:"not null;autoCreateTime"`
}

// TableName overrides the table name for PlayerBinding.
func (PlayerBinding) TableName() string { return "player_bindings" }

// RWArenaPendingBinding retains only the short-lived correlation needed to
// apply an authenticated Arena first-use decision to Cascade's durable owner.
type RWArenaPendingBinding struct {
	AttemptID  string    `gorm:"primaryKey;size:43"`
	CoreUUID   string    `gorm:"not null;size:32"`
	LaunchID   string    `gorm:"not null;size:43"`
	Deployment string    `gorm:"not null;size:64;index"`
	GameUUID   string    `gorm:"not null;size:255;index"`
	GameName   string    `gorm:"not null;size:255"`
	Decision   string    `gorm:"not null;size:16;default:pending"`
	ExpiresAt  time.Time `gorm:"not null;index"`
	PurgeAt    time.Time `gorm:"not null;index"`
	CreatedAt  time.Time `gorm:"not null;autoCreateTime"`
}

func (RWArenaPendingBinding) TableName() string { return "rw_arena_pending_bindings" }
