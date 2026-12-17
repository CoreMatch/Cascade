package database

import (
	"encoding/base64"
	"encoding/hex"
	"errors"
	"strings"
	"time"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
	gormlogger "gorm.io/gorm/logger"
)

var (
	ErrRWArenaBindingInvalid  = errors.New("invalid Arena binding decision")
	ErrRWArenaBindingUnknown  = errors.New("unknown Arena binding attempt")
	ErrRWArenaBindingExpired  = errors.New("expired Arena binding attempt")
	ErrRWArenaBindingConflict = errors.New("conflicting Arena binding decision")
)

// Arena queries and driver errors can contain private correlation and identity values.
func (s *GORMStore) rwArenaDB() *gorm.DB {
	return s.db.Session(&gorm.Session{Logger: gormlogger.Discard})
}

func (s *GORMStore) GetRWArenaBinding(gameUUID string) (*PlayerBinding, error) {
	return getBindingByGameUUID(s.rwArenaDB(), gameUUID)
}

func (s *GORMStore) SubmitRWArenaBinding(attemptID, coreUUID, launchID, deployment, gameUUID, gameName string) error {
	if !validRWArenaOpaque(attemptID) || !validRWArenaCoreUUID(coreUUID) || !validRWArenaOpaque(launchID) ||
		deployment == "" || len(deployment) > 64 || !validRWArenaGameIdentity(gameUUID, gameName) {
		return ErrRWArenaBindingInvalid
	}
	now := time.Now().UTC()
	pending := RWArenaPendingBinding{
		AttemptID: attemptID, CoreUUID: coreUUID, LaunchID: launchID, Deployment: deployment,
		GameUUID: gameUUID, GameName: gameName, Decision: "pending",
		ExpiresAt: now.Add(5 * time.Minute), PurgeAt: now.Add(10 * time.Minute),
	}
	return s.rwArenaDB().Transaction(func(tx *gorm.DB) error {
		var existing RWArenaPendingBinding
		err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
			Where("attempt_id = ?", attemptID).Take(&existing).Error
		if err == nil {
			if sameRWArenaPending(existing, pending) && existing.Decision == "pending" && now.Before(existing.ExpiresAt) {
				return nil
			}
			return ErrRWArenaBindingConflict
		}
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
		result := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&pending)
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected == 1 {
			return nil
		}
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
			Where("attempt_id = ?", attemptID).Take(&existing).Error; err != nil {
			return err
		}
		if sameRWArenaPending(existing, pending) && existing.Decision == "pending" && now.Before(existing.ExpiresAt) {
			return nil
		}
		return ErrRWArenaBindingConflict
	})
}

func sameRWArenaPending(a, b RWArenaPendingBinding) bool {
	return a.AttemptID == b.AttemptID && a.CoreUUID == b.CoreUUID && a.LaunchID == b.LaunchID &&
		a.Deployment == b.Deployment && a.GameUUID == b.GameUUID && a.GameName == b.GameName
}

func (s *GORMStore) ApplyRWArenaBindingDecision(attemptID, coreUUID, decision string) (string, error) {
	if !validRWArenaOpaque(attemptID) || !validRWArenaCoreUUID(coreUUID) ||
		(decision != "confirm" && decision != "cancel") {
		return "", ErrRWArenaBindingInvalid
	}
	var state string
	err := s.rwArenaDB().Transaction(func(tx *gorm.DB) error {
		var pending RWArenaPendingBinding
		err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
			Where("attempt_id = ?", attemptID).Take(&pending).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return ErrRWArenaBindingUnknown
		}
		if err != nil {
			return err
		}
		// MySQL's default collation can match a differently cased opaque ID.
		if pending.AttemptID != attemptID {
			return ErrRWArenaBindingUnknown
		}
		if pending.CoreUUID != coreUUID {
			return ErrRWArenaBindingConflict
		}
		if pending.Decision != "pending" {
			if (decision == "confirm" && pending.Decision == "confirmed") ||
				(decision == "cancel" && pending.Decision == "cancelled") {
				state = pending.Decision
				return nil
			}
			return ErrRWArenaBindingConflict
		}
		now := time.Now().UTC()
		if !now.Before(pending.ExpiresAt) {
			state = "expired"
			return tx.Model(&pending).Update("decision", state).Error
		}
		if decision == "confirm" {
			if err := claimRWArenaBinding(tx, pending.GameUUID, pending.GameName, coreUUID, now); err != nil {
				return err
			}
			state = "confirmed"
		} else {
			state = "cancelled"
		}
		return tx.Model(&pending).Updates(map[string]any{
			"decision": state,
			"purge_at": now.Add(10 * time.Minute),
		}).Error
	})
	return state, err
}

func claimRWArenaBinding(tx *gorm.DB, gameUUID, gameName, coreUUID string, now time.Time) error {
	// Let the unique insert arbitrate first claims. Locking a missing row
	// first can give two MySQL transactions conflicting insert gap locks.
	// Use a map so GORM does not replace false with the legacy model default.
	result := tx.Model(&PlayerBinding{}).Clauses(clause.OnConflict{DoNothing: true}).
		Create(map[string]any{
			"game_uuid":    gameUUID,
			"ha_user_uuid": coreUUID,
			"player_name":  gameName,
			"cbh":          1,
			"quick_auth":   false,
			"last_login":   now,
			"claimed_at":   now,
			"created_at":   now,
		})
	if result.Error != nil {
		return result.Error
	}
	var binding PlayerBinding
	if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
		Where("game_uuid = ?", gameUUID).Take(&binding).Error; err != nil {
		return err
	}
	if binding.CBH == 1 && binding.HAUserUUID == coreUUID {
		return nil
	}
	if binding.CBH != 0 || binding.HAUserUUID != "" {
		return ErrRWArenaBindingConflict
	}
	claimedAt := now
	result = tx.Model(&PlayerBinding{}).
		Where("game_uuid = ? AND cbh = 0 AND ha_user_uuid = ''", gameUUID).
		Updates(map[string]any{
			"ha_user_uuid": coreUUID,
			"player_name":  gameName,
			"cbh":          1,
			"quick_auth":   false,
			"claimed_at":   claimedAt,
			"last_login":   now,
		})
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 1 {
		return nil
	}
	return ErrRWArenaBindingConflict
}

func (s *GORMStore) PurgeRWArenaBindings(limit int) (int64, error) {
	if limit < 1 || limit > 1000 {
		limit = 256
	}
	db := s.rwArenaDB()
	var attempts []string
	if err := db.Model(&RWArenaPendingBinding{}).
		Where("purge_at <= ?", time.Now().UTC()).
		Order("purge_at ASC").Limit(limit).Pluck("attempt_id", &attempts).Error; err != nil {
		return 0, err
	}
	if len(attempts) == 0 {
		return 0, nil
	}
	result := db.Where("attempt_id IN ?", attempts).Delete(&RWArenaPendingBinding{})
	return result.RowsAffected, result.Error
}

func validRWArenaGameIdentity(gameUUID, gameName string) bool {
	return gameUUID != "" && len(gameUUID) <= 255 && utf8.ValidString(gameUUID) &&
		strings.TrimSpace(gameUUID) == gameUUID && !strings.ContainsFunc(gameUUID, unicode.IsControl) &&
		gameName != "" && len(gameName) <= 255 && utf8.ValidString(gameName) &&
		strings.TrimSpace(gameName) == gameName && len(utf16.Encode([]rune(gameName))) <= 64 &&
		!strings.ContainsFunc(gameName, unicode.IsControl)
}

func validRWArenaCoreUUID(value string) bool {
	if len(value) != 32 {
		return false
	}
	decoded, err := hex.DecodeString(value)
	return err == nil && hex.EncodeToString(decoded) == value
}

func validRWArenaOpaque(value string) bool {
	if len(value) != 43 {
		return false
	}
	decoded, err := base64.RawURLEncoding.Strict().DecodeString(value)
	return err == nil && len(decoded) == 32
}
