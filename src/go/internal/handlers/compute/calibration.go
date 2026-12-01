package compute

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/zhaochy1990/stride/internal/compute/calibration"
	"github.com/zhaochy1990/stride/internal/compute/calibrationsource"
	"github.com/zhaochy1990/stride/internal/job"
	"github.com/zhaochy1990/stride/internal/provider"
	"github.com/zhaochy1990/stride/internal/storage"
	"github.com/zhaochy1990/stride/internal/utils/timefmt"
)

// CalibrationJobType is the registered job_type for the calibration handler.
const CalibrationJobType = "calibration"

const CalibrationLookbackDays = calibration.ContractEvidenceWindowDays

// CalibrationStore is the read+write surface the calibration job needs: the
// calibration inputs (activities-in-window + timeseries/laps + daily RHR), the
// snapshot/zone writes, the same-day snapshot read that gates empty runs, and
// (#999) the per-user override the daily sync must honor.
type CalibrationStore interface {
	calibrationsource.CandidateReader
	calibrationsource.V3WindowStore
	storage.CalibrationReader
	CalibrationPolicy(context.Context) (storage.RunningCalibrationPolicy, error)
	UserCalibrationOverride(context.Context, string) (*storage.RunningCalibrationUserOverride, error)
	PublishRunningCalibration(context.Context, *storage.RunningCalibrationSnapshot, []storage.RunningCalibrationPaceZone, []storage.RunningCalibrationHRZone) (uint64, error)
	LatestRunningCalibrationSnapshotForVersion(context.Context, string, int, string) (*storage.RunningCalibrationSnapshot, error)
	LatestRunningCalibrationSnapshotForIdentity(context.Context, string, int, string, string) (*storage.RunningCalibrationSnapshot, error)
}

type calibrationInput struct {
	SelectionMode string   `json:"selection_mode"`
	Mode          string   `json:"mode"`
	LabelIDs      []string `json:"label_ids"`
	HealthDates   []string `json:"health_dates"`
}

type calibrationResult struct {
	User                string `json:"user"`
	Status              string `json:"status"`
	CalibrationSnapshot uint64 `json:"calibration_snapshot_id"`
	Activities          int    `json:"activities"`
	AlgorithmVersion    int    `json:"algorithm_version"`
	CandidateOnly       bool   `json:"candidate_only,omitempty"`
	// Echoes the sync's label_ids/health_dates so downstream steps
	// (compute → … → ability) keep seeing which batches this sync produced.
	// Since devops#921 the calibration step also sits in data_sync, where the
	// echo is load-bearing: incremental compute turns health_dates into
	// rest_confirmed rows and extends the PMC, and would noop without them.
	LabelIDs    []string `json:"label_ids,omitempty"`
	HealthDates []string `json:"health_dates,omitempty"`
}

// NewCalibration builds the calibration job handler. It estimates the athlete
// baseline over the trailing 180-day window and upserts the snapshot + zones.
// j.UserID is the subject athlete UUID.
func NewCalibration(store CalibrationStore) job.Handler {
	return NewCalibrationWithOptions(store, CalibrationOptions{})
}

// Candidate persistence requires an explicitly isolated caller. Production wiring
// always uses NewCalibration; this option does not change the active selector.
type CalibrationOptions struct {
	AllowCandidatePersistence bool
	// Separate from shadow permission: refreshes the selected active-v4 key only.
	AllowActiveCandidate bool
}

func NewCalibrationWithOptions(store CalibrationStore, options CalibrationOptions) job.Handler {
	return func(ctx context.Context, j *job.Job, hb job.Heartbeat) (string, error) {
		user := j.UserID
		if _, err := uuid.Parse(user); err != nil {
			return "", job.NewPermanentError("bad_partition",
				fmt.Errorf("calibration: partition key must be a user UUID: %w", err))
		}
		var in calibrationInput
		if j.InputJSON != "" {
			if err := json.Unmarshal([]byte(j.InputJSON), &in); err != nil {
				return "", job.NewPermanentError("bad_payload", fmt.Errorf("calibration: parse input: %w", err))
			}
		}
		policy, err := store.CalibrationPolicy(ctx)
		if err != nil {
			return "", err
		}
		// #999: a per-user override redirects this user's daily refresh to the
		// pinned (version, revision) identity. It is the user's explicit
		// selection and therefore an authorized active selection for exactly
		// this user — never a global change and never an option flag.
		override, err := store.UserCalibrationOverride(ctx, user)
		if err != nil {
			return "", err
		}
		version := policy.ActiveVersion
		overrideRevision := ""
		if override != nil {
			version = override.AlgorithmVersion
			overrideRevision = override.AlgorithmRevision
		}
		if in.SelectionMode != "" && in.SelectionMode != "active" && in.SelectionMode != "candidate" {
			return "", job.NewPermanentError("bad_payload", fmt.Errorf("invalid calibration selection"))
		}
		candidateOnly := in.SelectionMode == "candidate"
		if candidateOnly {
			if !options.AllowCandidatePersistence {
				return "", job.NewPermanentError("candidate_persistence_disabled", fmt.Errorf("candidate mode requires isolated explicit opt-in"))
			}
			if policy.CandidateVersion == nil {
				return "", job.NewPermanentError("candidate_not_configured", fmt.Errorf("candidate not configured"))
			}
			version = *policy.CandidateVersion
			overrideRevision = ""
			if version == policy.ActiveVersion || version == policy.FallbackVersion {
				return "", job.NewPermanentError("candidate_aliases_active_snapshot", fmt.Errorf("candidate persistence requires a distinct version from active and fallback"))
			}
		}
		if version != calibration.ModelVersion && !candidateOnly && !options.AllowActiveCandidate && override == nil {
			return "", job.NewPermanentError("candidate_persistence_disabled", fmt.Errorf("active v4 calibration requires explicit active constructor opt-in"))
		}
		asOf := timefmt.ShanghaiToday()
		// Empty-run gate (devops#931): an incremental sync that produced no new
		// activity pays the 180-day full-window recompute at most once per
		// Shanghai day. Keyed on label_ids only — provider health pulls re-write
		// the whole daily_health window on every sync (COROS re-delivers ~92
		// days each pull), so health_dates carries no new-data signal. The RHR
		// baseline is a smoothed window metric; same-day re-pulls add nothing
		// the once-per-day recompute misses. Full mode (explicit recompute
		// semantics) and standalone runs without a mode (the force-recalibrate
		// path) always recompute.
		day := asOf.Format("2006-01-02")
		if in.Mode == string(provider.SyncIncremental) && len(in.LabelIDs) == 0 {
			var snap *storage.RunningCalibrationSnapshot
			var err error
			if override != nil {
				// The empty-run gate must check the pinned identity, not just
				// the version: another revision's same-day row is not this
				// selection's snapshot.
				snap, err = store.LatestRunningCalibrationSnapshotForIdentity(ctx, user, version, overrideRevision, day)
			} else {
				snap, err = store.LatestRunningCalibrationSnapshotForVersion(ctx, user, version, day)
			}
			if err != nil {
				return "", err // infra fault -> retryable
			}
			if snap != nil && snap.AsOfDate == day {
				_ = hb("calibration", 100)
				out, _ := json.Marshal(calibrationResult{User: user, Status: "skipped_no_new_data", CalibrationSnapshot: snap.ID, AlgorithmVersion: version, CandidateOnly: candidateOnly, LabelIDs: in.LabelIDs, HealthDates: in.HealthDates})
				return string(out), nil
			}
		}
		var snapID uint64
		var activities int
		if override != nil && override.AlgorithmVersion == calibration.CandidateVersion && overrideRevision == calibration.EvolvedCandidateAlgorithmRevision {
			evolvedOut, err := runEvolvedCalibration(ctx, store, user, asOf)
			if err != nil {
				return "", err
			}
			var evolved struct {
				CalibrationSnapshot uint64 `json:"calibration_snapshot_id"`
			}
			if err := json.Unmarshal([]byte(evolvedOut), &evolved); err != nil {
				return "", err
			}
			snapID = evolved.CalibrationSnapshot
		} else if !candidateOnly && version == calibration.ModelVersion && in.Mode == string(provider.SyncIncremental) {
			dayOut, err := runIncrementalV3(ctx, store, user, asOf)
			if err != nil {
				return "", err
			}
			snapID, activities = dayOut.SnapshotID, dayOut.Activities
		} else {
			dayOut, err := runCalibrationVersion(ctx, store, user, asOf, version)
			if err != nil {
				return "", err // infra fault -> retryable
			}
			snapID = dayOut.SnapshotID
			activities = dayOut.Activities
		}
		_ = hb("calibration", 100)
		out, _ := json.Marshal(calibrationResult{User: user, Status: "ok", CalibrationSnapshot: snapID, Activities: activities, AlgorithmVersion: version, CandidateOnly: candidateOnly, LabelIDs: in.LabelIDs, HealthDates: in.HealthDates})
		return string(out), nil
	}
}

// CalibrationDayOutcome is one day's explicit result of the canonical
// per-day estimate (devops#1011): what was published, whether any center
// actually landed, the persisted fingerprint, and whether a pre-existing
// same-day row's fingerprint matched (验证 instead of rebuild).
type CalibrationDayOutcome struct {
	SnapshotID  uint64
	Activities  int
	CentersDone bool
	Fingerprint string
	Verified    bool
}

func runCalibration(ctx context.Context, store CalibrationStore, user string, asOf time.Time) (uint64, int, error) {
	out, err := runCalibrationVersion(ctx, store, user, asOf, calibration.ModelVersion)
	if err != nil {
		return 0, 0, err
	}
	return out.SnapshotID, out.Activities, err
}

func runCalibrationVersion(ctx context.Context, store CalibrationStore, user string, asOf time.Time, version int) (CalibrationDayOutcome, error) {
	var history []calibration.Activity
	var health []calibration.HealthRow
	var metadata []calibration.CandidateMetadata
	var err error
	strategy := calibration.StrategyV3
	if version == calibration.CandidateVersion {
		strategy = calibration.StrategyCandidate
		history, health, metadata, err = calibrationsource.LoadCandidate(ctx, store, user, "", asOf, CalibrationLookbackDays)
	} else {
		history, health, err = calibrationsource.Load(ctx, store, user, "", asOf, CalibrationLookbackDays)
	}
	if err != nil {
		return CalibrationDayOutcome{}, err
	}
	result, err := calibration.EstimateOfflineWithEvidence(strategy, history, asOf, health, metadata)
	if err != nil {
		return CalibrationDayOutcome{}, err
	}
	return publishCalibration(ctx, store, user, asOf, version, result, len(history))
}

func runIncrementalV3(ctx context.Context, store CalibrationStore, user string, asOf time.Time) (CalibrationDayOutcome, error) {
	result, n, err := calibrationsource.EstimateIncrementalV3(ctx, store, user, asOf, CalibrationLookbackDays)
	if err != nil {
		return CalibrationDayOutcome{}, err
	}
	return publishCalibration(ctx, store, user, asOf, calibration.ModelVersion, result, n)
}

func publishCalibration(ctx context.Context, store CalibrationStore, user string, asOf time.Time, version int, result calibration.OfflineResult, activities int) (CalibrationDayOutcome, error) {
	publication, err := calibrationDayPublication(user, result)
	if err != nil {
		return CalibrationDayOutcome{}, err
	}
	snapID, err := store.PublishRunningCalibration(ctx, publication.Snapshot, publication.PaceZones, publication.HRZones)
	if err != nil {
		return CalibrationDayOutcome{}, err
	}
	day := asOf.Format("2006-01-02")
	out := CalibrationDayOutcome{
		SnapshotID:  snapID,
		Activities:  activities,
		CentersDone: centersDone(result.Snapshot),
	}
	// The persisted fingerprint (SourceJSON) is written inside the publish;
	// read the row back and parse it so callers fingerprint exactly what
	// storage holds, never an in-memory recomputation.
	if after, err := store.LatestRunningCalibrationSnapshotForVersion(ctx, user, version, day); err == nil && after != nil && after.AsOfDate == day {
		out.Fingerprint = calibration.ParseSource(after.SourceJSON).Fingerprint
	}
	return out, nil
}

type CalibrationDayEstimate struct {
	storage.CalibrationPublication
	CentersDone bool
}

func EstimateCalibrationV3FromEvidence(user string, asOf time.Time, evidence []calibration.V3ActivityEvidence, health []calibration.HealthRow) (CalibrationDayEstimate, error) {
	result := calibration.EstimateV3Evidence(evidence, asOf, health)
	publication, err := calibrationDayPublication(user, result)
	if err != nil {
		return CalibrationDayEstimate{}, err
	}
	return CalibrationDayEstimate{CalibrationPublication: publication, CentersDone: centersDone(result.Snapshot)}, nil
}

func centersDone(snap calibration.Snapshot) bool {
	return snap.ThresholdHR != nil || snap.ThresholdSpeedMps != nil ||
		snap.RHRBaseline != nil || snap.HRMaxEstimate != nil ||
		snap.CriticalSpeedMps != nil || snap.CriticalPowerW != nil
}

func calibrationDayPublication(user string, result calibration.OfflineResult) (storage.CalibrationPublication, error) {
	row := toStorageSnapshot(user, result.Snapshot)
	// The in-place evolved v4 separates its rows from historical v4 by the
	// algorithm revision marker (#995); legacy strategies keep it empty.
	row.AlgorithmRevision = result.AlgorithmRevision
	source := calibration.SummarizeSource(result)
	raw, err := json.Marshal(source)
	if err != nil {
		return storage.CalibrationPublication{}, err
	}
	text := string(raw)
	row.SourceJSON = &text
	paceZones, hrZones := toStorageZones(calibration.ComputeTrainingZones(result.Snapshot))
	return storage.CalibrationPublication{Snapshot: row, PaceZones: paceZones, HRZones: hrZones}, nil
}

// RunCalibrationAsOfDay executes ONE day's canonical calibration estimate with
// that day's event cutoff and publishes it under the same (user, day, version)
// natural key as the ordinary same-day path — no second algorithm, no second
// tables (devops#1011, epic devops#1004 T07: the per-day step the explicit
// historical recompute shipped with, kept as the reference the single-worker
// executor of devops#1103 is verified against). Version must be the v3 model version: candidate
// historical writes stay unauthorized (ADR 0045/0046). A same-day row that
// already matches the fresh fingerprint is reported Verified instead of being
// treated as a rebuild.
func RunCalibrationAsOfDay(ctx context.Context, store CalibrationStore, user string, asOf time.Time, version int) (CalibrationDayOutcome, error) {
	if version != calibration.ModelVersion {
		return CalibrationDayOutcome{}, fmt.Errorf("calibration: historical per-day estimate supports the v3 model version only, got %d", version)
	}
	day := asOf.Format("2006-01-02")
	var priorFingerprint string
	if prior, err := store.LatestRunningCalibrationSnapshotForVersion(ctx, user, version, day); err == nil && prior != nil && prior.AsOfDate == day {
		priorFingerprint = calibration.ParseSource(prior.SourceJSON).Fingerprint
	}
	out, err := runCalibrationVersion(ctx, store, user, asOf, version)
	if err != nil {
		return CalibrationDayOutcome{}, err
	}
	if priorFingerprint != "" && out.Fingerprint == priorFingerprint {
		out.Verified = true
	}
	return out, nil
}

func toStorageSnapshot(user string, s calibration.Snapshot) *storage.RunningCalibrationSnapshot {
	return &storage.RunningCalibrationSnapshot{
		UserID:                   user,
		AsOfDate:                 s.AsOfDate.Format("2006-01-02"),
		AlgorithmVersion:         s.AlgorithmVersion,
		ThresholdHR:              s.ThresholdHR,
		ThresholdSpeedMps:        s.ThresholdSpeedMps,
		ThresholdHRConfidence:    string(s.ThresholdHRConfidence),
		ThresholdSpeedConfidence: string(s.ThresholdSpeedConfidence),
		RHRBaseline:              s.RHRBaseline,
		ObservedMaxHR:            s.ObservedMaxHR,
		HRMaxEstimate:            s.HRMaxEstimate,
		HRMaxConfidence:          string(s.HRMaxConfidence),
		HighHRReference:          s.HighHRReference,
		CriticalPowerW:           s.CriticalPowerW,
		CriticalSpeedMps:         s.CriticalSpeedMps,
		DPrimeM:                  s.DPrimeM,
		RiegelK:                  s.RiegelK,
		EnduranceIndex:           s.EnduranceIndex,
		SpeedIndex:               s.SpeedIndex,
		SpeedDurationConfidence:  string(s.SpeedDurationConfidence),
	}
}

// toStorageZones flattens the computed zone set into the two split storage
// tables: pace zones keep their pace/speed columns, HR zones keep their bpm
// columns.
func toStorageZones(zs calibration.ZoneSet) ([]storage.RunningCalibrationPaceZone, []storage.RunningCalibrationHRZone) {
	pace := make([]storage.RunningCalibrationPaceZone, 0, len(zs.PaceZones))
	for _, z := range zs.PaceZones {
		pace = append(pace, storage.RunningCalibrationPaceZone{
			Name:          z.Name,
			MinPaceSPerKm: z.MinPaceSPerKm,
			MaxPaceSPerKm: z.MaxPaceSPerKm,
			MinSpeedMps:   z.MinSpeedMps,
			MaxSpeedMps:   z.MaxSpeedMps,
			Confidence:    string(z.Confidence),
		})
	}
	hr := make([]storage.RunningCalibrationHRZone, 0, len(zs.HeartRateZones))
	for _, z := range zs.HeartRateZones {
		hr = append(hr, storage.RunningCalibrationHRZone{
			Name:       z.Name,
			MinBpm:     z.MinBpm,
			MaxBpm:     z.MaxBpm,
			Confidence: string(z.Confidence),
		})
	}
	return pace, hr
}
