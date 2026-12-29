package compute

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/zhaochy1990/stride/internal/compute/calibration"
	"github.com/zhaochy1990/stride/internal/compute/pb"
	"github.com/zhaochy1990/stride/internal/compute/trainingload"
	"github.com/zhaochy1990/stride/internal/compute/trainingloadsource"
	"github.com/zhaochy1990/stride/internal/compute/watchmap"
	"github.com/zhaochy1990/stride/internal/compute/zones"
	"github.com/zhaochy1990/stride/internal/job"
	"github.com/zhaochy1990/stride/internal/provider"
	"github.com/zhaochy1990/stride/internal/storage"
	"github.com/zhaochy1990/stride/internal/utils/timefmt"
)

// ComputeJobType is the registered job_type for the compute handler.
const ComputeJobType = "compute"

const trainingLoadLookbackDays = 365

// Heartbeat percent bands for the compute stages.
const (
	pctTrainingLoad  = 66
	pctActivityZones = 83
	pctPersonalBests = 99
)

// ComputeStore is the read+write surface the compute job needs. It READS the
// latest calibration snapshot (the calibration job owns writes) and reads the
// activity/health inputs; it writes per-activity load, STRIDE-calibrated zones,
// daily PMC and PBs.
type ComputeStore interface {
	storage.CalibrationReader
	// trainingloadsource.Reader = ActivitiesInWindow + ActivityTimeseries.
	trainingloadsource.Reader
	AllRunningActivities(ctx context.Context, userID string) ([]storage.Activity, error)
	ReplaceActivityTrainingLoad(ctx context.Context, userID string, rows []storage.ActivityTrainingLoad) error
	ReplaceActivityZones(ctx context.Context, userID, labelID string, rows []storage.ActivityZone) error
	ReplaceDailyTrainingLoad(ctx context.Context, userID string, rows []storage.DailyTrainingLoad) error
	DailyTrainingLoadBefore(ctx context.Context, userID, date string) (*storage.DailyTrainingLoad, error)
	AllDailyHealth(ctx context.Context, userID string) ([]storage.DailyHealth, error)
	AllDailyHRV(ctx context.Context, userID string) ([]storage.DailyHRV, error)
	PersonalBests(ctx context.Context, userID string) ([]storage.PersonalBest, error)
	UpsertPersonalBests(ctx context.Context, userID string, pbs []storage.PersonalBest) error
	ReplacePersonalBests(ctx context.Context, userID string, pbs []storage.PersonalBest) error
}

// computeInput is the compute step's InputJSON: the sync mode (threaded from the
// pipeline run), plus the activity labels and Shanghai health dates produced by
// the upstream watch_sync step.
type computeInput struct {
	SelectionMode string   `json:"selection_mode"`
	CandidateOnly bool     `json:"candidate_only"`
	Mode          string   `json:"mode"`
	LabelIDs      []string `json:"label_ids"`
	HealthDates   []string `json:"health_dates"`
}

type computeResult struct {
	User          string `json:"user"`
	Status        string `json:"status"`
	Mode          string `json:"mode"`
	Activities    int    `json:"activities"`
	PersonalBests int    `json:"personal_bests"`
	DailyLoadRows int    `json:"daily_load_rows"`
	// Echoes the sync's label_ids so downstream pipeline steps (route_shapes
	// → ability) keep seeing which activities this sync produced.
	LabelIDs []string `json:"label_ids,omitempty"`
}

// NewCompute builds the mode-aware compute handler. It reads the latest
// calibration snapshot as the baseline, then derives per-activity load, daily PMC
// and PBs — full over the window, or incrementally over only this sync's new
// activities. j.UserID is the subject athlete UUID.
func NewCompute(store ComputeStore) job.Handler {
	return NewComputeWithOptions(store, ActiveCalibrationOptions{})
}

func NewComputeWithOptions(store ComputeStore, options ActiveCalibrationOptions) job.Handler {
	return func(ctx context.Context, j *job.Job, hb job.Heartbeat) (string, error) {
		user := j.UserID
		if _, err := uuid.Parse(user); err != nil {
			return "", job.NewPermanentError("bad_partition",
				fmt.Errorf("compute: partition key must be a user UUID: %w", err))
		}
		var in computeInput
		if strings.TrimSpace(j.InputJSON) != "" {
			if err := json.Unmarshal([]byte(j.InputJSON), &in); err != nil {
				return "", job.NewPermanentError("bad_payload", fmt.Errorf("compute: parse input: %w", err))
			}
		}

		if in.SelectionMode == "candidate" || in.CandidateOnly {
			return "", job.NewPermanentError("candidate_derived_write_forbidden", fmt.Errorf("candidate preview cannot write active derived tables"))
		}
		ctx = storage.WithCalibrationCache(withActiveCalibrationOptions(ctx, options))
		bundle, err := storage.ReadCachedRunningCalibration(ctx, store, user, timefmt.ShanghaiToday().Format("2006-01-02"), storage.CalibrationActive)
		if err != nil {
			return "", err
		}
		snapRow := bundle.Snapshot
		if err := checkActiveCalibrationWrite(ctx, bundle); err != nil {
			if errors.Is(err, errActiveCalibrationIncomplete) {
				return unavailableActiveCalibrationResult(user, in), nil
			}
			return "", err
		}
		if snapRow == nil {
			return unavailableCalibrationResult(user, in), nil
		}
		cal := toTrainingLoadCalibration(snapRow)
		asOf := timefmt.ShanghaiToday()

		if in.Mode == string(provider.SyncIncremental) {
			out, err := runIncremental(ctx, store, user, in.LabelIDs, in.HealthDates, cal, asOf, hb)
			if errors.Is(err, errActiveCalibrationIncomplete) {
				return unavailableActiveCalibrationResult(user, in), nil
			}
			if errors.Is(err, errHistoricalCalibrationMissing) {
				return unavailableCalibrationResult(user, in), nil
			}
			return out, err
		}
		out, err := runFull(ctx, store, user, in.LabelIDs, cal, asOf, hb)
		if errors.Is(err, errActiveCalibrationIncomplete) {
			return unavailableActiveCalibrationResult(user, in), nil
		}
		if errors.Is(err, errHistoricalCalibrationMissing) {
			return unavailableCalibrationResult(user, in), nil
		}
		return out, err
	}
}

// runFull recomputes per-activity load over the trailing year, the daily PMC from
// a zero EWMA seed, and the full personal-bests set (replace-all).
func runFull(ctx context.Context, store ComputeStore, user string, labelIDs []string, cal trainingload.CalibrationSnapshot, asOf time.Time, hb job.Heartbeat) (string, error) {
	start := asOf.AddDate(0, 0, -trainingLoadLookbackDays)
	results, acts, err := loadAndComputeActivity(ctx, store, user, start, asOf, cal)
	if err != nil {
		return "", err
	}
	daily, err := computeDaily(ctx, store, user, results, start, asOf, nil)
	if err != nil {
		return "", err
	}
	if err := persistActivityLoad(ctx, store, user, results); err != nil {
		return "", err
	}
	if err := computeActivityZonesFor(ctx, store, user, acts); err != nil {
		return "", err
	}
	_ = hb("activity_zones", pctActivityZones)
	if err := persistDailyLoad(ctx, store, user, daily, start, nil); err != nil {
		return "", err
	}
	_ = hb("training_load", pctTrainingLoad)

	pbCount, err := runPersonalBestsFull(ctx, store, user)
	if err != nil {
		return "", err
	}
	_ = hb("personal_bests", pctPersonalBests)

	out, _ := json.Marshal(computeResult{User: user, Status: "full", Mode: "full", Activities: len(results), PersonalBests: pbCount, DailyLoadRows: len(daily), LabelIDs: labelIDs})
	return string(out), nil
}

// runIncremental computes load for this sync's new activity or health dates,
// extends the daily PMC from prior state over [earliest-changed-day, today], and
// upserts only the PBs a new activity improved.
func runIncremental(ctx context.Context, store ComputeStore, user string, labelIDs, healthDates []string, cal trainingload.CalibrationSnapshot, asOf time.Time, hb job.Heartbeat) (string, error) {
	if len(labelIDs) == 0 && len(healthDates) == 0 {
		out, _ := json.Marshal(computeResult{User: user, Status: "noop", Mode: "incremental"})
		return string(out), nil
	}
	// Locate the new activities among the user's running activities and the
	// earliest Shanghai day they touch — the recompute window start.
	all, err := store.AllRunningActivities(ctx, user)
	if err != nil {
		return "", err
	}
	newSet := make(map[string]bool, len(labelIDs))
	for _, id := range labelIDs {
		newSet[id] = true
	}
	var newActs []storage.Activity
	var minDay time.Time
	haveMin := false
	for _, a := range all {
		if !newSet[a.LabelID] {
			continue
		}
		newActs = append(newActs, a)
		d := timefmt.ShanghaiDay(a.Date)
		if !haveMin || d.Before(minDay) {
			minDay, haveMin = d, true
		}
	}
	// A health-only sync has no activity label but still proves that the watch
	// covered that Shanghai day. Include those dates so a zero-dose
	// rest_confirmed row is computed and the PMC reaches today.
	for _, raw := range healthDates {
		d, ok := parseDay(raw)
		if !ok || d.After(asOf) {
			continue
		}
		if !haveMin || d.Before(minDay) {
			minDay, haveMin = d, true
		}
	}
	if !haveMin {
		// The new labels were not running activities and no valid health date
		// reached this step, so there is no daily window to recompute.
		out, _ := json.Marshal(computeResult{User: user, Status: "noop_no_running", Mode: "incremental"})
		return string(out), nil
	}

	// Per-activity load over [minDay, asOf] (new + any recent existing) — upserted
	// by (user, label_id), leaving older rows untouched.
	results, acts, err := loadAndComputeActivity(ctx, store, user, minDay, asOf, cal)
	if err != nil {
		return "", err
	}
	// Resolve the actual seed and all day bundles before any derived write.
	prior, err := priorLoadState(ctx, store, user, minDay)
	if err != nil {
		return "", err
	}
	daily, err := computeDaily(ctx, store, user, results, minDay, asOf, prior.values())
	if err != nil {
		return "", err
	}
	if err := persistActivityLoad(ctx, store, user, results); err != nil {
		return "", err
	}
	if err := computeActivityZonesFor(ctx, store, user, acts); err != nil {
		return "", err
	}
	_ = hb("activity_zones", pctActivityZones)
	if err := persistDailyLoad(ctx, store, user, daily, minDay, prior); err != nil {
		return "", err
	}
	_ = hb("training_load", pctTrainingLoad)

	// PBs: compare only the new activities against the existing bests.
	pbCount, err := runPersonalBestsIncremental(ctx, store, user, newActs)
	if err != nil {
		return "", err
	}
	_ = hb("personal_bests", pctPersonalBests)

	out, _ := json.Marshal(computeResult{User: user, Status: "incremental", Mode: "incremental", Activities: len(results), PersonalBests: pbCount, DailyLoadRows: len(daily), LabelIDs: labelIDs})
	return string(out), nil
}

// loadAndComputeActivity loads every activity in [start, end] (with timeseries),
// computes its training load, and returns both the results and the loaded inputs
// (the caller reuses the samples for the STRIDE zone step, so the heavy
// timeseries fetch is not duplicated).
func loadAndComputeActivity(ctx context.Context, store ComputeStore, user string, start, end time.Time, cal trainingload.CalibrationSnapshot) ([]trainingload.ActivityLoadResult, []trainingload.ActivityInput, error) {
	acts, err := trainingloadsource.Load(ctx, store, user, "", start, end)
	if err != nil {
		return nil, nil, err
	}
	results := make([]trainingload.ActivityLoadResult, len(acts))
	for i, a := range acts {
		res, ok, err := DeriveActivityLoad(ctx, store, user, a)
		if err != nil {
			return nil, nil, err
		}
		if !ok {
			return nil, nil, errHistoricalCalibrationMissing
		}
		results[i] = res
	}
	return results, acts, nil
}

// computeActivityZonesFor writes STRIDE-calibrated zone rows (ADR 0019) for each
// running activity in acts, mirroring the Python post-sync ActivityZonesHandler:
// zone boundaries come from the calibration snapshot as-of the activity's
// Shanghai day, classified over the activity's timeseries samples. Non-running
// activities, activities with no samples, and activities with no as-of snapshot
// are skipped without error.
func computeActivityZonesFor(ctx context.Context, store ComputeStore, user string, acts []trainingload.ActivityInput) error {
	for i := range acts {
		rows, err := DeriveActivityZoneRows(ctx, store, user, &acts[i])
		if err != nil {
			return err
		}
		if rows == nil {
			continue
		}
		if err := store.ReplaceActivityZones(ctx, user, acts[i].LabelID, rows); err != nil {
			return err
		}
	}
	return nil
}

// DeriveActivityZoneRows computes one activity's calibrated zone rows with
// frozen provenance, or nil for an honest skip (not running, no samples, no
// as-of snapshot for the activity's day). Shared by the ordinary compute path
// and the explicit historical-metrics recompute (devops#1012).
func DeriveActivityZoneRows(ctx context.Context, store ComputeStore, user string, a *trainingload.ActivityInput) ([]storage.ActivityZone, error) {
	if !watchmap.IsRunningSport(a.Sport) || len(a.Samples) == 0 {
		return nil, nil
	}
	bundle, err := storage.ReadCachedRunningCalibration(ctx, store, user, timefmt.ShanghaiDayStr(a.ActivityDate), storage.CalibrationActive)
	if err != nil {
		return nil, err
	}
	if bundle.Snapshot == nil {
		return nil, nil
	}
	if err := checkActiveCalibrationWrite(ctx, bundle); err != nil {
		return nil, err
	}
	zs := persistedZoneSet(bundle)
	rows := toStorageActivityZones(user, zones.ComputeActivityTimeInZone(toZoneSamples(a.Samples), zs.PaceZones, zs.HeartRateZones))
	for i := range rows {
		rows[i].LabelID = a.LabelID
		if err := storage.FreezeCalibrationProvenance(&rows[i], []storage.CalibrationInput{bundle.FrozenInput()}, nil); err != nil {
			return nil, err
		}
	}
	return rows, nil
}

// toCalibrationSnapshot maps a persisted snapshot row onto the pure-compute
// calibration.Snapshot the zone math needs.
func toCalibrationSnapshot(s *storage.RunningCalibrationSnapshot) calibration.Snapshot {
	return calibration.Snapshot{
		ThresholdHR:              s.ThresholdHR,
		ThresholdSpeedMps:        s.ThresholdSpeedMps,
		ThresholdHRConfidence:    calibration.Confidence(s.ThresholdHRConfidence),
		ThresholdSpeedConfidence: calibration.Confidence(s.ThresholdSpeedConfidence),
		RHRBaseline:              s.RHRBaseline,
		ObservedMaxHR:            s.ObservedMaxHR,
		HRMaxEstimate:            s.HRMaxEstimate,
		HRMaxConfidence:          calibration.Confidence(s.HRMaxConfidence),
		HighHRReference:          s.HighHRReference,
		CriticalPowerW:           s.CriticalPowerW,
		CriticalSpeedMps:         s.CriticalSpeedMps,
		DPrimeM:                  s.DPrimeM,
		RiegelK:                  s.RiegelK,
		EnduranceIndex:           s.EnduranceIndex,
		SpeedIndex:               s.SpeedIndex,
		SpeedDurationConfidence:  calibration.Confidence(s.SpeedDurationConfidence),
		AlgorithmVersion:         s.AlgorithmVersion,
	}
}

// toZoneSamples maps trainingload samples (which carry watchmap-normalized
// elapsed / speed / HR) onto the zone-classifier sample shape, computing dwell
// from the elapsed seconds first.
func toZoneSamples(samples []trainingload.Sample) []zones.Sample {
	out := make([]zones.Sample, len(samples))
	if len(samples) == 0 {
		return out
	}
	elapsed := make([]*float64, len(samples))
	for i, s := range samples {
		elapsed[i] = s.ElapsedS
	}
	dwell := zones.DwellSeconds(elapsed)
	for i, s := range samples {
		out[i] = zones.Sample{DwellS: dwell[i], SpeedMps: s.SpeedMps, HRBpm: s.HeartRateBpm}
	}
	return out
}

// toStorageActivityZones stamps the tenant key on the compute rows (LabelID is
// stamped by ReplaceActivityZones).
func toStorageActivityZones(user string, rows []zones.Zone) []storage.ActivityZone {
	out := make([]storage.ActivityZone, len(rows))
	for i, z := range rows {
		out[i] = storage.ActivityZone{
			UserID:    user,
			ZoneType:  z.ZoneType,
			ZoneIndex: z.ZoneIndex,
			RangeMin:  z.RangeMin,
			RangeMax:  z.RangeMax,
			RangeUnit: z.RangeUnit,
			DurationS: z.DurationS,
			Percent:   z.Percent,
		}
	}
	return out
}

// computeDaily builds the daily PMC series for [start, end] from the given
// per-activity results and the user's health/HRV rows, seeded by priorState.
func computeDaily(ctx context.Context, store ComputeStore, user string, results []trainingload.ActivityLoadResult, start, end time.Time, prior *trainingload.PriorLoadState) ([]trainingload.DailyLoadResult, error) {
	health, err := store.AllDailyHealth(ctx, user)
	if err != nil {
		return nil, err
	}
	hrv, err := store.AllDailyHRV(ctx, user)
	if err != nil {
		return nil, err
	}
	calibrations := map[string]trainingload.CalibrationSnapshot{}
	for day := start; !day.After(end); day = day.AddDate(0, 0, 1) {
		date := day.Format("2006-01-02")
		b, err := storage.ReadCachedRunningCalibration(ctx, store, user, date, storage.CalibrationActive)
		if err != nil {
			return nil, err
		}
		if err := checkActiveCalibrationWrite(ctx, b); err != nil {
			return nil, err
		}
		if b.Snapshot != nil {
			calibrations[date] = toTrainingLoadCalibration(b.Snapshot)
		}
	}
	return trainingload.ComputeDailyLoadSeries(results, toLoadHealth(health), toLoadHRV(hrv), nil, start, end, prior, nil, calibrations), nil
}

// priorLoadState reads the last daily row strictly before minDay as the EWMA seed
// for an incremental recompute (nil when there is none, e.g. before onboarding).
type priorLoadSnapshot struct {
	trainingload.PriorLoadState
	seed storage.CalibrationSeed
}

// SeedFromDailyRow rebuilds the explainable EWMA seed from a persisted daily
// row: a provenance-verifiable row seeds frozen_seed (with digest), anything
// else seeds legacy_seed_lineage_unavailable. One implementation shared by
// the ordinary incremental path and the historical recompute's staged chain.
func SeedFromDailyRow(row storage.DailyTrainingLoad) (trainingload.PriorLoadState, storage.CalibrationSeed) {
	seed := storage.CalibrationSeed{Date: row.Date, AcuteLoad: row.AcuteLoad, ChronicLoad: row.ChronicLoad, State: "legacy_seed_lineage_unavailable"}
	if p, state := storage.ReadCalibrationProvenance(row); state == "available" {
		seed.ProvenanceDigest, seed.State = p.OutputDigest, "frozen_seed"
	}
	return trainingload.PriorLoadState{AcuteLoad: row.AcuteLoad, ChronicLoad: row.ChronicLoad}, seed
}

func (p *priorLoadSnapshot) values() *trainingload.PriorLoadState {
	if p == nil {
		return nil
	}
	values := p.PriorLoadState
	return &values
}
func priorLoadState(ctx context.Context, store ComputeStore, user string, minDay time.Time) (*priorLoadSnapshot, error) {
	row, err := store.DailyTrainingLoadBefore(ctx, user, minDay.Format("2006-01-02"))
	if err != nil {
		return nil, err
	}
	if row == nil {
		return nil, nil
	}
	values, seed := SeedFromDailyRow(*row)
	return &priorLoadSnapshot{PriorLoadState: values, seed: seed}, nil
}

// runPersonalBestsFull scans all running activities and replaces the PB set.
func runPersonalBestsFull(ctx context.Context, store ComputeStore, user string) (int, error) {
	acts, err := store.AllRunningActivities(ctx, user)
	if err != nil {
		return 0, err
	}
	entries, err := pb.DetectPersonalBests(PBActivitiesFromRows(acts), PBTimeseriesFetch(ctx, store, user))
	if err != nil {
		return 0, err
	}
	rows := make([]storage.PersonalBest, 0, len(entries))
	for _, e := range entries {
		rows = append(rows, PBRawFromEntry(e))
	}
	if err := store.ReplacePersonalBests(ctx, user, rows); err != nil {
		return 0, err
	}
	return len(rows), nil
}

// runPersonalBestsIncremental detects PBs among only the new activities and
// upserts the distances that beat (or newly set) an existing best.
func runPersonalBestsIncremental(ctx context.Context, store ComputeStore, user string, newActs []storage.Activity) (int, error) {
	if len(newActs) == 0 {
		return 0, nil
	}
	existing, err := store.PersonalBests(ctx, user)
	if err != nil {
		return 0, err
	}
	bestByDistance := make(map[string]float64, len(existing))
	for _, e := range existing {
		bestByDistance[e.Distance] = e.PBTimeSec
	}
	entries, err := pb.DetectPersonalBests(PBActivitiesFromRows(newActs), PBTimeseriesFetch(ctx, store, user))
	if err != nil {
		return 0, err
	}
	var changed []storage.PersonalBest
	for _, e := range entries {
		prev, ok := bestByDistance[e.Distance]
		if !ok || e.PBTimeSec < prev {
			changed = append(changed, PBRawFromEntry(e))
		}
	}
	if err := store.UpsertPersonalBests(ctx, user, changed); err != nil {
		return 0, err
	}
	return len(changed), nil
}

// PBTimeseriesFetch builds the detector's timeseries fetch over the store.
func PBTimeseriesFetch(ctx context.Context, store ComputeStore, user string) func(string) ([]pb.TSPoint, error) {
	return func(labelID string) ([]pb.TSPoint, error) {
		ts, err := store.ActivityTimeseries(ctx, user, labelID)
		if err != nil {
			return nil, err
		}
		out := make([]pb.TSPoint, len(ts))
		for i, p := range ts {
			out[i] = pb.TSPoint{Timestamp: p.Timestamp, Distance: p.Distance}
		}
		return out, nil
	}
}

// PBActivitiesFromRows maps storage activity rows onto the detector inputs.
func PBActivitiesFromRows(acts []storage.Activity) []pb.Activity {
	out := make([]pb.Activity, len(acts))
	for i, a := range acts {
		out[i] = pb.Activity{
			LabelID:   a.LabelID,
			Name:      a.Name,
			Date:      a.Date,
			DistanceM: a.DistanceM,
			DurationS: a.DurationS,
			Pauses:    a.Pauses,
			SportType: a.SportType,
		}
	}
	return out
}

// PBRawFromEntry maps a detector entry onto the persisted row shape.
func PBRawFromEntry(e pb.Entry) storage.PersonalBest {
	achievedAt := e.AchievedAt
	source := e.Source
	var achievedPtr, sourcePtr *string
	if achievedAt != "" {
		achievedPtr = &achievedAt
	}
	if source != "" {
		sourcePtr = &source
	}
	return storage.PersonalBest{
		Distance:   e.Distance,
		PBTimeSec:  e.PBTimeSec,
		AchievedAt: achievedPtr,
		Source:     sourcePtr,
		EntryJSON:  pb.EntryJSON(e),
	}
}

func toTrainingLoadCalibration(s *storage.RunningCalibrationSnapshot) trainingload.CalibrationSnapshot {
	calID := int(s.ID)
	return trainingload.CalibrationSnapshot{
		RHRBaseline:       s.RHRBaseline,
		HRMaxEstimate:     s.HRMaxEstimate,
		ThresholdHR:       s.ThresholdHR,
		ThresholdSpeedMps: s.ThresholdSpeedMps,
		CriticalPowerW:    s.CriticalPowerW,
		ID:                &calID,
		AlgorithmVersion:  trainingload.ModelVersion,
	}
}

func mapActivityRows(user string, results []trainingload.ActivityLoadResult) []storage.ActivityTrainingLoad {
	rows := make([]storage.ActivityTrainingLoad, len(results))
	for i, r := range results {
		rows[i] = toStorageActivityLoad(user, r)
	}
	return rows
}

func mapDailyRows(user string, daily []trainingload.DailyLoadResult) []storage.DailyTrainingLoad {
	rows := make([]storage.DailyTrainingLoad, len(daily))
	for i, d := range daily {
		rows[i] = toStorageDailyLoad(user, d)
	}
	return rows
}

func toStorageActivityLoad(user string, r trainingload.ActivityLoadResult) storage.ActivityTrainingLoad {
	return storage.ActivityTrainingLoad{
		UserID:                 user,
		LabelID:                r.LabelID,
		ActivityDate:           r.ActivityDate.Format("2006-01-02"),
		Sport:                  strPtr(r.Sport),
		SessionClass:           strPtr(string(r.SessionClass)),
		SessionSubtype:         r.SessionSubtype,
		HasRITWork:             r.HasRITWork,
		AlgorithmVersion:       r.AlgorithmVersion,
		CalibrationID:          r.CalibrationID,
		CardioLoadRaw:          r.CardioLoadRaw,
		CardioTSS:              r.CardioTSS,
		ExternalTSS:            r.ExternalTSS,
		HighIntensityTSS:       r.HighIntensityTSS,
		MechanicalLoad:         r.MechanicalLoad,
		SubjectiveInternalLoad: r.SubjectiveInternalLoad,
		TrainingDose:           r.TrainingDose,
		TrainingDoseSource:     r.TrainingDoseSource,
		CardioCoverage:         r.CardioCoverage,
		ExternalCoverage:       r.ExternalCoverage,
		HighIntensityCoverage:  r.HighIntensityCoverage,
		CoverageStatus:         string(r.CoverageStatus),
		LoadConfidence:         strPtr(string(r.LoadConfidence)),
		ExcludedFromPMC:        r.ExcludedFromPMC,
		ReasonsJSON:            jsonStrings(r.Reasons),
	}
}

func toStorageDailyLoad(user string, d trainingload.DailyLoadResult) storage.DailyTrainingLoad {
	return storage.DailyTrainingLoad{
		UserID:               user,
		Date:                 d.Date.Format("2006-01-02"),
		AlgorithmVersion:     d.AlgorithmVersion,
		CalibrationID:        d.CalibrationID,
		TrainingDose:         d.TrainingDose,
		AcuteLoad:            d.AcuteLoad,
		ChronicLoad:          d.ChronicLoad,
		Form:                 d.Form,
		LoadRatio:            d.LoadRatio,
		CoverageStatus:       string(d.CoverageStatus),
		ReadinessGate:        strPtr(d.ReadinessGate),
		ReadinessReasonsJSON: jsonStrings(d.ReadinessReasons),
	}
}

func toLoadHealth(rows []storage.DailyHealth) []trainingload.HealthRow {
	out := make([]trainingload.HealthRow, 0, len(rows))
	for _, r := range rows {
		d, ok := parseDay(r.Date)
		if !ok {
			continue
		}
		out = append(out, trainingload.HealthRow{
			Date:        d,
			RHR:         intToFloat(r.RHR),
			SleepTotalS: intToFloat(r.SleepTotalS),
			SleepScore:  intToFloat(r.SleepScore),
		})
	}
	return out
}

func toLoadHRV(rows []storage.DailyHRV) []trainingload.HrvRow {
	out := make([]trainingload.HrvRow, 0, len(rows))
	for _, r := range rows {
		d, ok := parseDay(r.Date)
		if !ok {
			continue
		}
		out = append(out, trainingload.HrvRow{
			Date:         d,
			LastNightAvg: intToFloat(r.LastNightAvg),
			Status:       r.Status,
		})
	}
	return out
}

var errHistoricalCalibrationMissing = errors.New("historical calibration unavailable")

func unavailableCalibrationResult(user string, in computeInput) string {
	result := map[string]any{"user": user, "mode": in.Mode, "status": "unavailable_historical_calibration", "reason": "explicit_historical_calibration_required", "derived_rows_written": 0}
	if len(in.LabelIDs) > 0 {
		result["label_ids"] = in.LabelIDs
	}
	if len(in.HealthDates) > 0 {
		result["health_dates"] = in.HealthDates
	}
	raw, _ := json.Marshal(result)
	return string(raw)
}

func persistedZoneSet(b storage.CalibrationBundle) calibration.ZoneSet {
	var out calibration.ZoneSet
	for _, z := range b.PaceZones {
		out.PaceZones = append(out.PaceZones, calibration.PaceZone{Name: z.Name, MinPaceSPerKm: z.MinPaceSPerKm, MaxPaceSPerKm: z.MaxPaceSPerKm, MinSpeedMps: z.MinSpeedMps, MaxSpeedMps: z.MaxSpeedMps, Confidence: calibration.Confidence(z.Confidence)})
	}
	for _, z := range b.HRZones {
		out.HeartRateZones = append(out.HeartRateZones, calibration.HeartRateZone{Name: z.Name, MinBpm: z.MinBpm, MaxBpm: z.MaxBpm, Confidence: calibration.Confidence(z.Confidence)})
	}
	return out
}
func persistActivityLoad(ctx context.Context, store ComputeStore, user string, results []trainingload.ActivityLoadResult) error {
	rows, err := DeriveActivityLoadRows(ctx, store, user, results)
	if err != nil {
		return err
	}
	return store.ReplaceActivityTrainingLoad(ctx, user, rows)
}
func persistDailyLoad(ctx context.Context, store ComputeStore, user string, daily []trainingload.DailyLoadResult, start time.Time, prior *priorLoadSnapshot) error {
	var seed *storage.CalibrationSeed
	if prior != nil {
		frozen := prior.seed
		seed = &frozen
	} else {
		seed = &storage.CalibrationSeed{State: "explicit_zero_anchor", Date: start.Format("2006-01-02")}
	}
	rows, _, err := DeriveDailyLoadRows(ctx, store, user, daily, seed)
	if err != nil {
		return err
	}
	return store.ReplaceDailyTrainingLoad(ctx, user, rows)
}

func unavailableActiveCalibrationResult(user string, in computeInput) string {
	raw, _ := json.Marshal(map[string]any{"user": user, "status": "unavailable_active_calibration", "reason": "candidate_baseline_incomplete", "derived_rows_written": 0, "label_ids": in.LabelIDs, "health_dates": in.HealthDates})
	return string(raw)
}
