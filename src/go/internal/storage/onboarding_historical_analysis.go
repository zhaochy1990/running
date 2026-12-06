package storage

import (
	"context"
	"gorm.io/gorm"
)

const OnboardingHistoricalActor = "onboarding_historical_analysis"

// A historical publication belongs to the binding and a frozen bundle. Reuse
// manual publications too, including sessions past the recent refresh horizon.
const onboardingHistoricalPublication = `
	FROM historical_metrics_recompute_runs AS m
	JOIN historical_recompute_runs AS c
	  ON c.run_id = m.calibration_run_id AND c.user_id = m.user_id
	 AND c.binding_revision = m.binding_revision
	 AND c.bundle_fingerprint = m.calibration_bundle_fingerprint
	 AND c.state IN ('completed', 'completed_with_gaps')
	WHERE m.state IN ('completed', 'completed_with_gaps')
	  AND m.published_at IS NOT NULL AND m.output_fingerprint IS NOT NULL
`

func (s *Store) OnboardingHistoricalPublication(ctx context.Context, sess *OnboardingSyncSession) (*HistoricalMetricsRun, error) {
	var runs []HistoricalMetricsRun
	err := s.db.WithContext(ctx).Raw("SELECT m.* "+onboardingHistoricalPublication+
		" AND m.user_id = ? AND m.binding_revision = ? AND m.created_at >= ? ORDER BY m.published_at DESC, m.run_id DESC LIMIT 1",
		sess.UserID, sess.BindingRevision, sess.CreatedAt).Scan(&runs).Error
	if len(runs) == 0 || err != nil {
		return nil, err
	}
	return &runs[0], nil
}

// OnboardingHistoricalRuns uses the existing durable run ledgers to reconcile
// interrupted and in-flight work. The newest active runs can include manual
// work; older bindings must finish fencing out before an automatic claim.
type OnboardingHistoricalRuns struct {
	Calibration       *HistoricalRecomputeRun
	Metrics           *HistoricalMetricsRun
	ActiveCalibration *HistoricalRecomputeRun
	ActiveMetrics     *HistoricalMetricsRun
}

func (s *Store) ReadOnboardingHistoricalRuns(ctx context.Context, sess *OnboardingSyncSession) (OnboardingHistoricalRuns, error) {
	result := OnboardingHistoricalRuns{}
	db := s.db.WithContext(ctx)
	scope := func(model any) *gorm.DB {
		return db.Model(model).Where("user_id = ? AND binding_revision = ? AND created_at >= ?",
			sess.UserID, sess.BindingRevision, sess.CreatedAt)
	}
	latest := func(query *gorm.DB, out any) error {
		return query.Order("created_at DESC, run_id DESC").Limit(1).Find(out).Error
	}
	var cal HistoricalRecomputeRun
	var metrics HistoricalMetricsRun
	var activeMetrics HistoricalMetricsRun
	if err := latest(scope(&cal), &cal); err != nil {
		return result, err
	}
	if err := latest(scope(&metrics), &metrics); err != nil {
		return result, err
	}
	if cal.RunID != "" {
		result.Calibration = &cal
	}
	if metrics.RunID != "" {
		result.Metrics = &metrics
	}
	active, err := s.ActiveHistoricalRecomputeRunByUser(ctx, sess.UserID)
	if err != nil {
		return result, err
	}
	result.ActiveCalibration = active
	if err := latest(db.Model(&activeMetrics).Where("user_id = ? AND state IN ?", sess.UserID,
		[]string{HistoricalMetricsStatePending, HistoricalMetricsStateRunning}), &activeMetrics); err != nil {
		return result, err
	}
	if activeMetrics.RunID != "" {
		result.ActiveMetrics = &activeMetrics
	}
	return result, nil
}

// OnboardingHistoricalDigestBounds pins all imported raw inputs for a
// first-sync attempt, including newly imported activity days after midnight.
// The calculation window remains unchanged. Manual runs keep their original
// event-day input bound and fingerprint.
func OnboardingHistoricalDigestBounds(actor, from, to string) (string, string) {
	if actor == OnboardingHistoricalActor {
		return "0000-01-01", "9999-12-31"
	}
	return from, to
}

// OnboardingHistoricalRecentEvidence describes published evidence from the
// selected run that falls within the original snapshot's coverage.
type OnboardingHistoricalRecentEvidence struct {
	Activities int
	Loads      int
	Zones      int
	Ability    bool `gorm:"column:has_ability"`
}

func (s *Store) ReadOnboardingHistoricalRecentEvidence(ctx context.Context, run *HistoricalMetricsRun, from, to, asOf string) (OnboardingHistoricalRecentEvidence, error) {
	var evidence OnboardingHistoricalRecentEvidence
	err := s.db.WithContext(ctx).Raw(`
		SELECT COUNT(*) AS activities,
		       COALESCE(SUM(artifact.kind = 'activity_load' AND l.training_dose IS NOT NULL
		         AND JSON_TYPE(JSON_EXTRACT(artifact.payload, '$.TrainingDose')) IN ('INTEGER', 'DOUBLE', 'DECIMAL')
		         AND JSON_UNQUOTE(JSON_EXTRACT(artifact.payload, '$.ExcludedFromPMC')) = 'false'), 0) AS loads,
		       COALESCE(SUM(EXISTS (
		         SELECT 1 FROM historical_metrics_recompute_staged z
		         JOIN activity_zones az ON az.user_id = a.user_id AND az.label_id = a.label_id
		         WHERE z.run_id = artifact.run_id AND z.kind = 'activity_zones' AND z.item_key = a.label_id
		           AND JSON_CONTAINS(z.payload, '{"ZoneType":"heartRate"}')
		           AND az.zone_type = 'heartRate'
		       )), 0) AS zones,
		       EXISTS (SELECT 1 FROM ability_snapshot ability
		         WHERE ability.user_id = ? AND ability.date = ? AND ? AND ability.level = 'L4'
		           AND ability.value IS NOT NULL AND ability.computed_at >= ?) AS has_ability
		FROM historical_metrics_recompute_staged artifact
		JOIN activities a ON a.user_id = ? AND a.label_id = artifact.item_key
		LEFT JOIN activity_training_load l ON l.user_id = a.user_id AND l.label_id = a.label_id
		WHERE artifact.run_id = ? AND artifact.kind IN ('activity_load', 'activity_skip')
		  AND DATE(a.date + INTERVAL 8 HOUR) BETWEEN ? AND ?
	`, run.UserID, asOf, asOf == run.AnalysisAsOfDay, run.PublishedAt, run.UserID, run.RunID, from, to).Scan(&evidence).Error
	return evidence, err
}
