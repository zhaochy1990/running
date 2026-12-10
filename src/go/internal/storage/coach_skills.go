package storage

import (
	"context"
	"errors"
	"maps"
	"slices"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

var (
	ErrCoachRevision = errors.New("coach_revision_conflict")
	ErrCoachVersion  = errors.New("coach_version_exists")
	ErrCoachNotFound = errors.New("coach_not_found")
	ErrCoachBinding  = errors.New("invalid_skill_binding")
)

type CoachSkillPackage struct {
	ID          string            `json:"id"`
	Version     string            `json:"version,omitempty"`
	Title       string            `json:"title"`
	Description string            `json:"description"`
	Files       map[string]string `json:"files"`
}

type CoachSkillDraft struct {
	ID          string            `gorm:"primaryKey;type:varbinary(80)" json:"id"`
	Title       string            `gorm:"size:200;not null" json:"title"`
	Description string            `gorm:"type:text;not null" json:"description"`
	Revision    int64             `gorm:"not null" json:"revision"`
	Files       map[string]string `gorm:"serializer:json;type:longtext;not null" json:"files"`
	ActorID     string            `gorm:"size:128;not null" json:"actor_id"`
	UpdatedAt   time.Time         `json:"updated_at"`
}

type CoachSkillVersion struct {
	SkillID     string            `gorm:"primaryKey;type:varbinary(80)" json:"-"`
	Version     string            `gorm:"primaryKey;type:varbinary(80)" json:"version"`
	Title       string            `gorm:"size:200;not null" json:"title"`
	Description string            `gorm:"type:text;not null" json:"description"`
	Files       map[string]string `gorm:"serializer:json;type:longtext;not null" json:"files"`
	Entry       string            `gorm:"size:64;not null" json:"entry"`
	Tools       []string          `gorm:"serializer:json;type:text;not null" json:"tools"`
	ActorID     string            `gorm:"size:128;not null" json:"actor_id"`
	CreatedAt   time.Time         `json:"created_at"`
}

func (v CoachSkillVersion) Package() CoachSkillPackage {
	return CoachSkillPackage{ID: v.SkillID, Version: v.Version, Title: v.Title, Description: v.Description, Files: v.Files}
}

func (d CoachSkillDraft) Package(version string) CoachSkillPackage {
	return CoachSkillPackage{ID: d.ID, Version: version, Title: d.Title, Description: d.Description, Files: d.Files}
}

type CoachSkillRef struct {
	SkillID string `json:"skill_id"`
	Version string `json:"version"`
}

type CoachBindings map[string][]CoachSkillRef

type CoachSkillRelease struct {
	ID                string              `gorm:"primaryKey;type:char(36)" json:"id"`
	Generation        string              `gorm:"type:varbinary(80);not null;index" json:"generation"`
	Bindings          CoachBindings       `gorm:"serializer:json;type:longtext;not null" json:"bindings"`
	Skills            []CoachSkillPackage `gorm:"serializer:json;type:longtext;not null" json:"skills,omitempty"`
	ActorID           string              `gorm:"size:128;not null" json:"actor_id"`
	RollbackOf        *string             `gorm:"type:char(36)" json:"rollback_of,omitempty"`
	PreviousReleaseID *string             `gorm:"type:char(36)" json:"previous_release_id"`
	CreatedAt         time.Time           `gorm:"index" json:"created_at"`
}

type coachSkillActive struct {
	Generation string  `gorm:"primaryKey;type:varbinary(80)"`
	ReleaseID  *string `gorm:"type:char(36)"`
}

func (s *Store) AutoMigrateCoachSkills(ctx context.Context) error {
	return s.db.WithContext(ctx).AutoMigrate(&CoachSkillDraft{}, &CoachSkillVersion{}, &CoachSkillRelease{}, &coachSkillActive{}, &coachPlanJobRelease{})
}

func (s *Store) CoachSkillDraft(ctx context.Context, id string) (CoachSkillDraft, error) {
	var draft CoachSkillDraft
	err := s.db.WithContext(ctx).First(&draft, "id = ?", id).Error
	return draft, coachLookupError(err)
}

func coachLookupError(err error) error {
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return ErrCoachNotFound
	}
	return err
}

func (s *Store) SaveCoachSkillDraft(ctx context.Context, p CoachSkillPackage, revision int64, actor string) (int64, error) {
	draft := CoachSkillDraft{ID: p.ID, Title: p.Title, Description: p.Description, Files: p.Files, Revision: revision + 1, ActorID: actor}
	db := s.db.WithContext(ctx)
	if revision == 0 {
		err := db.Create(&draft).Error
		if isDuplicateKey(err) {
			return 0, ErrCoachRevision
		}
		return draft.Revision, err
	}
	updated := db.Model(&CoachSkillDraft{}).Where("id = ? AND revision = ?", p.ID, revision).Select("title", "description", "files", "revision", "actor_id", "updated_at").Updates(&draft)
	if updated.Error == nil && updated.RowsAffected != 1 {
		return 0, ErrCoachRevision
	}
	return draft.Revision, updated.Error
}

type CoachSkillSummary struct {
	ID            string   `json:"id"`
	Title         string   `json:"title"`
	Description   string   `json:"description"`
	DraftRevision int64    `json:"draft_revision"`
	HasDraft      bool     `json:"has_draft"`
	Versions      []string `json:"versions"`
}

func (s *Store) CoachSkills(ctx context.Context) ([]CoachSkillSummary, error) {
	db := s.db.WithContext(ctx)
	var drafts []CoachSkillDraft
	if err := db.Select("id", "title", "description", "revision").Order("id").Find(&drafts).Error; err != nil {
		return nil, err
	}
	var published []CoachSkillVersion
	if err := db.Select("skill_id", "version").Order("created_at DESC, version DESC").Find(&published).Error; err != nil {
		return nil, err
	}
	versions := make(map[string][]string)
	for _, v := range published {
		versions[v.SkillID] = append(versions[v.SkillID], v.Version)
	}
	out := make([]CoachSkillSummary, 0, len(drafts))
	for _, d := range drafts {
		labels := versions[d.ID]
		if labels == nil {
			labels = []string{}
		}
		out = append(out, CoachSkillSummary{d.ID, d.Title, d.Description, d.Revision, true, labels})
	}
	return out, nil
}

func (s *Store) CoachSkillVersions(ctx context.Context, id string) ([]CoachSkillVersion, error) {
	versions := []CoachSkillVersion{}
	err := s.db.WithContext(ctx).Where("skill_id = ?", id).Order("created_at DESC, version DESC").Find(&versions).Error
	return versions, err
}

func (s *Store) CoachSkillVersion(ctx context.Context, ref CoachSkillRef) (CoachSkillVersion, error) {
	var row CoachSkillVersion
	err := s.db.WithContext(ctx).First(&row, "skill_id = ? AND version = ?", ref.SkillID, ref.Version).Error
	return row, coachLookupError(err)
}

func (s *Store) PublishCoachSkill(ctx context.Context, id, version string, revision int64, entry string, tools []string, actor string) error {
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var d CoachSkillDraft
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&d, "id = ?", id).Error; err != nil {
			return coachLookupError(err)
		}
		if d.Revision != revision {
			return ErrCoachRevision
		}
		v := CoachSkillVersion{SkillID: id, Version: version, Title: d.Title, Description: d.Description, Files: d.Files, Tools: tools, Entry: entry, ActorID: actor}
		err := tx.Create(&v).Error
		if isDuplicateKey(err) {
			return ErrCoachVersion
		}
		return err
	})
}

type CoachSkillSeed struct {
	CoachSkillPackage
	Entry string
	Tools []string
}

func (s *Store) BootstrapCoachSkills(ctx context.Context, seeds []CoachSkillSeed, actor string) error {
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		for _, seed := range seeds {
			draft := CoachSkillDraft{ID: seed.ID, Title: seed.Title, Description: seed.Description, Files: seed.Files, Revision: 1, ActorID: actor}
			if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&draft).Error; err != nil {
				return err
			}
			v := CoachSkillVersion{SkillID: seed.ID, Version: seed.Version, Title: seed.Title, Description: seed.Description, Files: seed.Files, Tools: seed.Tools, Entry: seed.Entry, ActorID: actor}
			if err := tx.Create(&v).Error; err != nil {
				if !isDuplicateKey(err) {
					return err
				}
				var old CoachSkillVersion
				if err := tx.First(&old, "skill_id = ? AND version = ?", seed.ID, seed.Version).Error; err != nil {
					return err
				}
				if old.Title != v.Title || old.Description != v.Description || old.Entry != v.Entry || !maps.Equal(old.Files, v.Files) || !slices.Equal(old.Tools, v.Tools) {
					return ErrCoachVersion
				}
			}
		}
		return nil
	})
}

func (s *Store) CoachRelease(ctx context.Context, id string) (*CoachSkillRelease, error) {
	var row CoachSkillRelease
	err := s.db.WithContext(ctx).First(&row, "id = ?", id).Error
	return &row, coachLookupError(err)
}

func (s *Store) ActiveCoachRelease(ctx context.Context, generation string) (*CoachSkillRelease, error) {
	var active coachSkillActive
	err := s.db.WithContext(ctx).First(&active, "generation = ?", generation).Error
	if errors.Is(err, gorm.ErrRecordNotFound) || (err == nil && active.ReleaseID == nil) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var row CoachSkillRelease
	if err := s.db.WithContext(ctx).First(&row, "id = ? AND generation = ?", *active.ReleaseID, generation).Error; err != nil {
		return nil, err
	}
	return &row, nil
}

func (s *Store) CoachReleases(ctx context.Context, generation string) (*string, []CoachSkillRelease, error) {
	var active coachSkillActive
	rows := []CoachSkillRelease{}
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		err := tx.First(&active, "generation = ?", generation).Error
		if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
		return tx.Omit("skills").Where("generation = ?", generation).Order("created_at DESC, id DESC").Find(&rows).Error
	})
	return active.ReleaseID, rows, err
}

func (s *Store) ActivateCoachRelease(ctx context.Context, generation string, expected *string, bindings CoachBindings, rollback *string, actor string) (*CoachSkillRelease, error) {
	row := &CoachSkillRelease{ID: uuid.NewString(), Generation: generation, Bindings: bindings, RollbackOf: rollback, ActorID: actor, Skills: []CoachSkillPackage{}}
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		active := coachSkillActive{Generation: generation}
		if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&active).Error; err != nil {
			return err
		}
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&active, "generation = ?", generation).Error; err != nil {
			return err
		}
		if (active.ReleaseID == nil) != (expected == nil) || (expected != nil && *active.ReleaseID != *expected) {
			return ErrCoachRevision
		}
		row.PreviousReleaseID = active.ReleaseID
		if rollback != nil {
			var previous CoachSkillRelease
			if err := tx.First(&previous, "id = ? AND generation = ?", *rollback, generation).Error; err != nil {
				return coachLookupError(err)
			}
			row.Bindings, row.Skills = previous.Bindings, previous.Skills
		} else {
			for _, entry := range slices.Sorted(maps.Keys(bindings)) {
				for _, ref := range bindings[entry] {
					var v CoachSkillVersion
					if err := tx.First(&v, "skill_id = ? AND version = ?", ref.SkillID, ref.Version).Error; err != nil {
						return coachLookupError(err)
					}
					if v.Entry != entry {
						return ErrCoachBinding
					}
					row.Skills = append(row.Skills, v.Package())
				}
			}
		}
		if err := tx.Create(row).Error; err != nil {
			return err
		}
		return tx.Model(&active).Update("release_id", row.ID).Error
	})
	if err != nil {
		return nil, err
	}
	return row, nil
}
