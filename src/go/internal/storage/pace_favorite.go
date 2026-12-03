package storage

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"gorm.io/gorm"
)

const MaxPaceFavorites = 20

var (
	ErrPaceFavoriteLimit         = errors.New("pace favorite limit reached")
	ErrPaceFavoriteAccountErased = errors.New("pace favorite account erased")
)

type PaceFavorite struct {
	ID          uint64          `gorm:"primaryKey;autoIncrement" json:"id,string"`
	UserID      string          `gorm:"size:64;not null;uniqueIndex:uq_pace_favorite_content,priority:1;index:idx_pace_favorite_created,priority:1" json:"-"`
	Digest      []byte          `gorm:"type:binary(32);not null;uniqueIndex:uq_pace_favorite_content,priority:2" json:"-"`
	Name        string          `gorm:"size:24;not null" json:"name"`
	CreatedAt   time.Time       `gorm:"not null;index:idx_pace_favorite_created,priority:2" json:"created_at"`
	Calculation json.RawMessage `gorm:"type:json;not null" json:"calculation"`
}

func (PaceFavorite) TableName() string { return "pace_favorite" }

func (s *Store) ListPaceFavorites(ctx context.Context, userID string) ([]PaceFavorite, error) {
	uid, err := canonicalUserID(userID)
	if err != nil {
		return nil, err
	}
	rows := make([]PaceFavorite, 0)
	err = s.db.WithContext(ctx).Where("user_id = ?", uid).Order("created_at DESC, id DESC").Find(&rows).Error
	return rows, err
}

func (s *Store) CreatePaceFavorite(ctx context.Context, userID, name string, calculation json.RawMessage) (PaceFavorite, bool, error) {
	uid, err := canonicalUserID(userID)
	if err != nil {
		return PaceFavorite{}, false, err
	}
	digest := sha256.Sum256([]byte(name + "\x00" + string(calculation)))
	var row PaceFavorite
	var created bool
	err = s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		fence, err := lockAccountWrites(tx, uid)
		if err != nil {
			return fmt.Errorf("lock pace favorites for write: %w", err)
		}
		if fence.Erased {
			return ErrPaceFavoriteAccountErased
		}
		err = tx.Where("user_id = ? AND digest = ?", uid, digest[:]).Take(&row).Error
		if err == nil {
			return nil
		}
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
		var count int64
		if err := tx.Model(&PaceFavorite{}).Where("user_id = ?", uid).Count(&count).Error; err != nil {
			return err
		}
		if count >= MaxPaceFavorites {
			return ErrPaceFavoriteLimit
		}
		row = PaceFavorite{
			UserID: uid, Digest: digest[:], Name: name,
			CreatedAt: time.Now().UTC().Truncate(time.Millisecond), Calculation: calculation,
		}
		if err := tx.Create(&row).Error; err != nil {
			return err
		}
		created = true
		return nil
	})
	return row, created, err
}

func (s *Store) DeletePaceFavorite(ctx context.Context, userID string, id uint64) (bool, error) {
	uid, err := canonicalUserID(userID)
	if err != nil {
		return false, err
	}
	result := s.db.WithContext(ctx).Where("user_id = ? AND id = ?", uid, id).Delete(&PaceFavorite{})
	return result.RowsAffected != 0, result.Error
}
