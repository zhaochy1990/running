package storage

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

var ErrGatewayConflict = errors.New("gateway configuration has changed")
var ErrGatewayNotFound = errors.New("gateway entry not found")

type GatewayCatalogEntry struct {
	Kind          string `json:"-" gorm:"size:16;primaryKey"`
	ID            string `json:"id" gorm:"size:64;primaryKey"`
	DraftRevision uint64 `json:"draft_revision" gorm:"not null"`
	ActiveVersion uint64 `json:"active_version" gorm:"not null"`
}

type GatewayRevision struct {
	Kind        string          `json:"-" gorm:"size:16;primaryKey"`
	ID          string          `json:"-" gorm:"size:64;primaryKey"`
	Revision    uint64          `json:"revision" gorm:"primaryKey;autoIncrement:false"`
	Config      json.RawMessage `json:"config" gorm:"type:json;not null"`
	Snapshot    json.RawMessage `json:"snapshot,omitempty" gorm:"type:json"`
	SavedBy     string          `json:"saved_by" gorm:"size:191;not null"`
	SavedAt     time.Time       `json:"saved_at" gorm:"not null"`
	PublishedAt *time.Time      `json:"published_at"`
	PublishedBy string          `json:"published_by,omitempty" gorm:"size:191;not null"`
}

type GatewayCall struct {
	ID            string    `json:"call_id" gorm:"size:36;primaryKey"`
	ToolID        string    `json:"tool_id" gorm:"size:64;not null"`
	ToolVersion   uint64    `json:"tool_version,omitempty" gorm:"not null"`
	DraftRevision uint64    `json:"draft_revision,omitempty" gorm:"not null"`
	DataSourceID  string    `json:"data_source_id" gorm:"size:64;not null"`
	SourceVersion uint64    `json:"data_source_version,omitempty" gorm:"not null"`
	EntryPoint    string    `json:"entry_point" gorm:"size:16;not null"`
	SkillID       string    `json:"skill_id,omitempty" gorm:"size:64"`
	SkillVersion  uint64    `json:"skill_version,omitempty" gorm:"not null;default:0"`
	ActorID       string    `json:"actor_id,omitempty" gorm:"size:191;not null"`
	TurnID        string    `json:"turn_id,omitempty" gorm:"size:191;index;not null"`
	StartedAt     time.Time `json:"started_at" gorm:"index;not null"`
	DurationMS    int64     `json:"duration_ms" gorm:"not null"`
	Outcome       string    `json:"outcome" gorm:"size:40;not null"`
	Validation    string    `json:"output_validation" gorm:"size:16;not null"`
	UpstreamCode  int       `json:"upstream_status,omitempty" gorm:"not null"`
}

type gatewayConfirmation struct {
	ID        string    `gorm:"size:36;primaryKey"`
	Digest    string    `gorm:"size:64;not null"`
	ExpiresAt time.Time `gorm:"index;not null"`
}

func (s *Store) AutoMigrateGateway(ctx context.Context) error {
	return s.db.WithContext(ctx).AutoMigrate(&GatewayCatalogEntry{}, &GatewayRevision{}, &GatewayCall{}, &gatewayConfirmation{}, &GatewaySkillTrial{})
}

type GatewayCatalogItem struct {
	GatewayCatalogEntry `gorm:"embedded"`
	Config              json.RawMessage `json:"config"`
}

func (s *Store) GatewayCatalog(ctx context.Context, kind string) ([]GatewayCatalogItem, error) {
	entries := []GatewayCatalogItem{}
	err := s.db.WithContext(ctx).Table("gateway_catalog_entries AS entry").
		Select("entry.*, revision.config").
		Joins("JOIN gateway_revisions AS revision ON revision.kind = entry.kind AND revision.id = entry.id AND revision.revision = entry.draft_revision").
		Where("entry.kind = ?", kind).Order("entry.id").Scan(&entries).Error
	return entries, err
}

func (s *Store) GatewayHistory(ctx context.Context, kind, id string) (GatewayCatalogEntry, []GatewayRevision, error) {
	var entry GatewayCatalogEntry
	revisions := []GatewayRevision{}
	db := s.db.WithContext(ctx)
	if err := db.Where("kind = ? AND id = ?", kind, id).Take(&entry).Error; err != nil {
		return entry, nil, gatewayLookupError(err)
	}
	err := db.Where("kind = ? AND id = ? AND revision <= ?", kind, id, entry.DraftRevision).
		Order("revision DESC").Find(&revisions).Error
	return entry, revisions, err
}

func (s *Store) GatewayConfig(ctx context.Context, kind, id string, revision uint64, published bool) (GatewayRevision, error) {
	var result GatewayRevision
	db := s.db.WithContext(ctx)
	if revision == 0 {
		var entry GatewayCatalogEntry
		if err := db.Where("kind = ? AND id = ?", kind, id).Take(&entry).Error; err != nil {
			return result, gatewayLookupError(err)
		}
		revision = entry.ActiveVersion
	}
	if published {
		db = db.Where("published_at IS NOT NULL")
	}
	err := db.Where("kind = ? AND id = ? AND revision = ?", kind, id, revision).Take(&result).Error
	return result, gatewayLookupError(err)
}

type GatewayToolVersion struct {
	ToolID  string `json:"tool_id"`
	Version uint64 `json:"version"`
}

func (s *Store) GatewayPublishedToolVersions(ctx context.Context, versions []GatewayToolVersion) ([]GatewayRevision, error) {
	results := make([]GatewayRevision, len(versions))
	if len(versions) == 0 {
		return results, nil
	}
	pairs := make([][]any, 0, len(versions))
	for _, version := range versions {
		pairs = append(pairs, []any{version.ToolID, version.Version})
	}
	var rows []GatewayRevision
	if err := s.db.WithContext(ctx).Select("id", "revision", "config").
		Where("kind = ? AND published_at IS NOT NULL AND (id, revision) IN ?", "tool", pairs).
		Find(&rows).Error; err != nil {
		return nil, err
	}
	byVersion := make(map[GatewayToolVersion]GatewayRevision, len(rows))
	for _, row := range rows {
		byVersion[GatewayToolVersion{ToolID: row.ID, Version: row.Revision}] = row
	}
	for i, version := range versions {
		row, found := byVersion[version]
		if !found {
			return nil, ErrGatewayNotFound
		}
		results[i] = row
	}
	return results, nil
}

func gatewayLookupError(err error) error {
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return ErrGatewayNotFound
	}
	return err
}

func (s *Store) SaveGatewayDraft(ctx context.Context, kind, id, actor string, previous uint64, config json.RawMessage) (GatewayRevision, error) {
	result := GatewayRevision{Kind: kind, ID: id, Revision: previous + 1, Config: config, SavedBy: actor, SavedAt: time.Now().UTC()}
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if previous == 0 {
			insert := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&GatewayCatalogEntry{Kind: kind, ID: id, DraftRevision: 1})
			if insert.Error != nil {
				return insert.Error
			}
			if insert.RowsAffected != 1 {
				return ErrGatewayConflict
			}
		} else {
			update := tx.Model(&GatewayCatalogEntry{}).
				Where("kind = ? AND id = ? AND draft_revision = ?", kind, id, previous).
				Update("draft_revision", result.Revision)
			if update.Error != nil {
				return update.Error
			}
			if update.RowsAffected != 1 {
				return ErrGatewayConflict
			}
		}
		return tx.Create(&result).Error
	})
	return result, err
}

func (s *Store) PublishGatewayDraft(ctx context.Context, kind, id, actor string, revision uint64) error {
	return s.publishGatewayDraft(ctx, kind, id, actor, revision, nil)
}

func (s *Store) PublishGatewaySkill(ctx context.Context, kind, id, actor string, revision uint64, snapshot json.RawMessage) error {
	return s.publishGatewayDraft(ctx, kind, id, actor, revision, snapshot)
}

func (s *Store) publishGatewayDraft(ctx context.Context, kind, id, actor string, revision uint64, snapshot json.RawMessage) error {
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		update := tx.Model(&GatewayCatalogEntry{}).
			Where("kind = ? AND id = ? AND draft_revision = ? AND active_version < ?", kind, id, revision, revision).
			Update("active_version", revision)
		if update.Error != nil {
			return update.Error
		}
		if update.RowsAffected != 1 {
			return ErrGatewayConflict
		}
		fields := map[string]any{"published_at": time.Now().UTC(), "published_by": actor}
		if len(snapshot) > 0 {
			fields["snapshot"] = snapshot
		}
		publish := tx.Model(&GatewayRevision{}).
			Where("kind = ? AND id = ? AND revision = ? AND published_at IS NULL", kind, id, revision).
			Updates(fields)
		if publish.Error != nil {
			return publish.Error
		}
		if publish.RowsAffected != 1 {
			return ErrGatewayConflict
		}
		return nil
	})
}

func (s *Store) CreateGatewayConfirmation(ctx context.Context, id, digest string, expiresAt time.Time) error {
	db := s.db.WithContext(ctx)
	if err := db.Where("expires_at <= ?", time.Now().UTC()).Delete(&gatewayConfirmation{}).Error; err != nil {
		return err
	}
	return db.Create(&gatewayConfirmation{ID: id, Digest: digest, ExpiresAt: expiresAt}).Error
}

func (s *Store) UseGatewayConfirmation(ctx context.Context, id, digest string) (bool, error) {
	result := s.db.WithContext(ctx).
		Where("id = ? AND digest = ? AND expires_at > ?", id, digest, time.Now().UTC()).
		Delete(&gatewayConfirmation{})
	return result.RowsAffected == 1, result.Error
}

func (s *Store) StartGatewayCall(ctx context.Context, call GatewayCall) error {
	return s.db.WithContext(ctx).Create(&call).Error
}

func (s *Store) FinishGatewayCall(ctx context.Context, call GatewayCall) error {
	return s.db.WithContext(ctx).Model(&GatewayCall{}).Where("id = ?", call.ID).Updates(map[string]any{
		"outcome": call.Outcome, "validation": call.Validation, "duration_ms": call.DurationMS,
		"upstream_code": call.UpstreamCode, "source_version": call.SourceVersion,
	}).Error
}

func (s *Store) GatewayCalls(ctx context.Context, toolID string) ([]GatewayCall, error) {
	calls := []GatewayCall{}
	db := s.db.WithContext(ctx)
	if toolID != "" {
		db = db.Where("tool_id = ?", toolID)
	}
	err := db.Order("started_at DESC, id DESC").Limit(100).Find(&calls).Error
	return calls, err
}

func (s *Store) GatewayCall(ctx context.Context, id string) (GatewayCall, error) {
	var call GatewayCall
	err := s.db.WithContext(ctx).Where("id = ?", id).Take(&call).Error
	return call, gatewayLookupError(err)
}
