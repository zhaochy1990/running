package onboardingsync

import (
	"context"

	"github.com/zhaochy1990/stride/internal/storage"
)

func (s *Service) projectPublishedRecentEvidence(ctx context.Context, published *storage.HistoricalMetricsRun, v *View) error {
	recent := v.RecentAnalysis
	if recent == nil || recent.ComputedAt.After(*published.PublishedAt) ||
		recent.AsOfDay < published.TargetFromDay || recent.AsOfDay > published.TargetToDay {
		return nil
	}
	hasGap := false
	for _, name := range []string{"load", "zones", "ability"} {
		hasGap = hasGap || recent.Domains[name].Reason == "historical_calibration_missing"
	}
	if !hasGap {
		return nil
	}
	from, to := published.TargetToDay, published.TargetFromDay
	if recent.CoverageFrom != nil && recent.CoverageTo != nil && *recent.CoverageFrom >= published.TargetFromDay && *recent.CoverageTo <= published.TargetToDay {
		from, to = *recent.CoverageFrom, *recent.CoverageTo
	}
	evidence, err := s.store.ReadOnboardingHistoricalRecentEvidence(ctx, published, from, to, recent.AsOfDay)
	if err != nil {
		return err
	}
	ability := 0
	if evidence.Ability {
		ability = 1
	}
	for _, domain := range []struct {
		name             string
		available, total int
	}{
		{"load", evidence.Loads, evidence.Activities},
		{"zones", evidence.Zones, evidence.Activities},
		{"ability", ability, 1},
	} {
		if recent.Domains[domain.name].Reason != "historical_calibration_missing" {
			continue
		}
		switch {
		case domain.available == 0:
			recent.Domains[domain.name] = AnalysisDomainView{Status: "unavailable", Reason: "no_published_evidence"}
		case domain.available < domain.total:
			recent.Domains[domain.name] = AnalysisDomainView{Status: "partial", Reason: "historical_recompute_coverage_gap"}
		default:
			recent.Domains[domain.name] = AnalysisDomainView{Status: "ready"}
		}
	}
	ready, usable := 0, 0
	for _, domain := range recent.Domains {
		if domain.Status == "ready" {
			ready++
		}
		if domain.Status == "ready" || domain.Status == "partial" {
			usable++
		}
	}
	switch {
	case ready == len(recent.Domains):
		recent.Status = storage.OnboardingAnalysisStatusReady
	case usable > 0:
		recent.Status = storage.OnboardingAnalysisStatusPartial
	default:
		recent.Status = storage.OnboardingAnalysisStatusUnavailable
	}
	if v.Readiness.RecentAnalysis == ReadinessFailed || v.Readiness.RecentAnalysis == ReadinessNotStarted {
		return nil
	}
	v.Readiness.RecentAnalysis = Readiness(recent.Status)
	for i := range v.Stages {
		if v.Stages[i].Stage == storage.OnboardingSyncStageRecentAnalysis && v.Stages[i].Readiness != ReadinessFailed {
			v.Stages[i].Readiness = v.Readiness.RecentAnalysis
		}
	}
	return nil
}
