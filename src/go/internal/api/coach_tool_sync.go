package api

import (
	"context"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/zhaochy1990/stride/internal/job"
	"github.com/zhaochy1990/stride/internal/storage"
)

func (r coachToolRoutes) syncCoverage(c *gin.Context) {
	ctx := c.Request.Context()
	session, err := r.store.GetOnboardingSyncSession(ctx, c.Param("user"))
	if err != nil || session == nil {
		r.respond(c, nil, err)
		return
	}
	initial, err := r.store.PipelineRunByID(ctx, session.InitialRunID)
	if err != nil {
		r.respond(c, nil, err)
		return
	}
	steps := append([]job.PipelineStep{}, initial.Steps...)
	backfillRunning := false
	if session.BackfillRunID != "" {
		backfill, err := r.store.PipelineRunByID(ctx, session.BackfillRunID)
		if err != nil {
			r.respond(c, nil, err)
			return
		}
		steps = append(steps, backfill.Steps...)
		backfillRunning = backfill.Status == job.StatusQueued || backfill.Status == job.StatusRunning
	}
	rows, err := r.store.ListOnboardingSyncStageCoverage(ctx, session.SessionID)
	if err != nil {
		r.respond(c, nil, err)
		return
	}
	coverage := make([]gin.H, 0, len(rows))
	for _, row := range rows {
		coverage = append(coverage, gin.H{
			"stage": row.Stage, "status": row.Status, "target_from": row.TargetFrom, "target_to": row.TargetTo,
			"scanned_from": row.ScannedFrom, "scanned_to": row.ScannedTo, "observed_from": row.ObservedFrom,
			"observed_to": row.ObservedTo, "gaps_json": row.GapsJSON, "last_error": row.LastError,
		})
	}
	recent, err := r.store.GetOnboardingRecentAnalysis(ctx, session.SessionID)
	if err != nil {
		r.respond(c, nil, err)
		return
	}
	var analysis gin.H
	if recent != nil {
		analysis = gin.H{
			"as_of_day": recent.AsOfDay, "status": recent.Status, "stale": recent.Stale,
			"domains_json": recent.DomainsJSON, "coverage_from": recent.CoverageFrom, "coverage_to": recent.CoverageTo,
			"input_fingerprint": recent.InputFingerprint, "computed_at": recent.ComputedAt,
		}
	}
	response := gin.H{
		"pipeline": gin.H{
			"initial_run_id": session.InitialRunID, "provider": session.Provider, "binding_revision": session.BindingRevision,
			"anchor_day": session.AnchorDay, "state": session.State, "backfill_running": backfillRunning,
			"last_error": session.LastError, "updated_at": session.UpdatedAt,
		},
		"coverage": coverage, "steps": steps, "analysis": analysis, "historical": nil,
	}
	for _, step := range steps {
		if step.Name == "historical_metrics" {
			if step.Status == job.StatusDone && step.Outcome != "skipped" {
				historical, err := r.syncHistoricalCoverage(ctx, session, recent)
				if err != nil {
					r.respond(c, nil, err)
					return
				}
				response["historical"] = historical
			}
			break
		}
	}
	r.respond(c, response, nil)
}

func (r coachToolRoutes) syncHistoricalCoverage(ctx context.Context, session *storage.OnboardingSyncSession, recent *storage.OnboardingRecentAnalysis) (gin.H, error) {
	run, err := r.store.OnboardingHistoricalPublication(ctx, session)
	if err != nil || run == nil {
		return nil, err
	}
	readiness := "ready"
	if run.State == "completed_with_gaps" {
		readiness = "ready_with_gaps"
	}
	output := gin.H{"readiness": readiness}
	if recent == nil || recent.DomainsJSON == nil || !strings.Contains(*recent.DomainsJSON, "historical_calibration_missing") ||
		run.PublishedAt == nil || recent.ComputedAt.After(*run.PublishedAt) || recent.AsOfDay < run.TargetFromDay || recent.AsOfDay > run.TargetToDay {
		return output, nil
	}
	from, to := run.TargetToDay, run.TargetFromDay
	if recent.CoverageFrom != nil && recent.CoverageTo != nil && *recent.CoverageFrom >= run.TargetFromDay && *recent.CoverageTo <= run.TargetToDay {
		from, to = *recent.CoverageFrom, *recent.CoverageTo
	}
	evidence, err := r.store.ReadOnboardingHistoricalRecentEvidence(ctx, run, from, to, recent.AsOfDay)
	if err != nil {
		return nil, err
	}
	output["recentEvidence"] = gin.H{"activities": evidence.Activities, "loads": evidence.Loads, "zones": evidence.Zones, "ability": evidence.Ability}
	return output, nil
}
