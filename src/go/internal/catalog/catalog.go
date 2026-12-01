// Package catalog is the shared source of truth for the job types and pipelines
// the system knows about, plus whether an end user may initiate each one. Both
// cmd/worker (which registers the matching handlers) and cmd/api (which
// validates create requests and builds the pipeline registry) import it.
//
// The API process cannot consult the worker's live handler registry — it runs
// in a different binary — so this catalog is the API-side source of truth for
// "is this a valid name" and "may a user create it". Job-type names here MUST
// match the handler names registered in cmd/worker; a name present here but not
// registered will pass the API's 400 check yet poison at dispatch (ADR 0012).
package catalog

import (
	"encoding/json"

	"github.com/zhaochy1990/stride/internal/pipeline"
)

// Canonical job-type names. Keep in sync with cmd/worker's registerHandlers.
const (
	// JobTypeHello is the deploy smoke handler (internal-only).
	JobTypeHello = "hello"
	// JobTypeWatchSync syncs one user's watch data; a user may trigger their own.
	JobTypeWatchSync = "watch_sync"
	// JobTypeCalibration computes the 180-day athlete baseline (HRmax/LTHR/
	// threshold/RHR/CP + zones). Internal-only: it is a step of the onboarding
	// pipeline and (later) a weekly job.
	JobTypeCalibration = "calibration"
	// JobTypeCompute derives per-activity load, daily PMC and PBs from synced data
	// + the latest calibration. Mode-aware (full|incremental). Internal-only: it is
	// the compute step of the data_sync / onboarding pipelines.
	JobTypeCompute = "compute"
	// JobTypeAbility computes + persists the 4-layer ability snapshot for a
	// Shanghai day. Mode-aware (full|backfill). Internal-only: it is a step of the
	// sync pipelines (ability failure must not fail the sync).
	JobTypeAbility = "ability"
	// JobTypeUserCalibration is the #999 single-user closed loop over the
	// evolved v4: publish (idempotent snapshot + per-user override activation
	// in one transaction), revoke (restore the global selection), and a bounded
	// derived recompute under the currently effective selection. Internal-only;
	// not part of any pipeline — an authorized operator enqueues it explicitly
	// for one target user.
	JobTypeUserCalibration = "user_calibration"
	// JobTypeRaceDetection classifies synced HM/FM-distance outdoor/track runs.
	// It is optional inside sync pipelines: terminal failure remains observable
	// on the step while the pipeline advances to deterministic compute.
	JobTypeRaceDetection = "race_detection"
	// JobTypeRaceDetectionBackfill is the internal one-time all-history scan.
	JobTypeRaceDetectionBackfill = "race_detection_backfill"
	// JobTypeRouteThumbnails is the retired PNG-rendering step (devops#829).
	// Deprecated: the sync pipeline stopped producing route-thumbnail PNGs and
	// uploading them to COS — route_thumb_json is the only trace channel now.
	// The type stays cataloged and worker-registered as a no-op tombstone for
	// one version so in-flight pipeline runs (whose stored definitions still
	// carry the step) and stale operator triggers dispatch cleanly instead of
	// terminally failing on an unknown job type. Remove with the next
	// contract-cleanup pass once no pre-retirement run can still be alive.
	JobTypeRouteThumbnails = "route_thumbnails"
	// JobTypeRouteShapes fills activities.route_thumb_json for the subject
	// athlete's activities that have GPS but no stored shape (devops#829). It is
	// the compute-only successor of the retired route_thumbnails PNG step and
	// the sync pipelines' trace channel: no PNG is rendered, COS is not
	// touched, and route_thumb_url is never written. Optional inside sync
	// pipelines: the shape is cosmetic, so a terminal failure stays observable
	// on its step while the pipeline advances.
	JobTypeRouteShapes = "route_shapes"
	// JobTypeRouteThumbnailsShapeBackfill is the internal compute-only backfill
	// (devops#830): it fills activities.route_thumb_json for historical rows
	// that have GPS but no stored shape — no PNG is rendered and COS is not
	// touched.
	JobTypeRouteThumbnailsShapeBackfill = "route_thumbnails_shape_backfill"
	// JobTypeRaceCalendar syncs the external World Athletics competition
	// calendar (label road races) into the race_calendar table. It is a system
	// job (no subject user): internal-only, the final step of the
	// race_calendar_sync pipeline started by the daily cron workflow.
	// It consumes the endpoint/api_key its upstream step discovered, falling
	// back to the configured key when absent.
	JobTypeRaceCalendar = "race_calendar_sync"
	// JobTypeFetchWAAPIKey discovers the current World Athletics AppSync
	// endpoint + API key from the site's JS bundle (the key is public) and
	// returns {"endpoint":...,"api_key":...} for the calendar step, so the daily
	// sync survives upstream key rotation. Internal-only, optional pipeline step.
	JobTypeFetchWAAPIKey = "fetch_wa_api_key"
	// JobTypeChinaAthRaceCalendar syncs the 中国田协 (China Athletics
	// Association) competition catalogue into the race_calendar table. It is a
	// system job (no subject user): internal-only, the single step of the
	// chinaath_race_calendar_sync pipeline started by the daily cron workflow.
	JobTypeChinaAthRaceCalendar = "chinaath_race_calendar_sync"
	// JobTypeHomeCityRecompute recomputes every user's resident city from
	// activity GPS starts + watch-named activity cities and upserts
	// user_home_city, appending a history row on city changes. A system job
	// (no subject user): internal-only, the single step of the
	// homecity_recompute pipeline started by the weekly cron workflow.
	JobTypeHomeCityRecompute = "homecity_recompute"
	// JobTypeProviderActivityFetch pulls one provider activity's full data
	// (FIT download first, open-platform pull on fallback) for an event the
	// webhook receiver recorded (devops#287). The input points at the
	// provider_events row — the authoritative payload. Internal-only: created
	// exclusively by the webhook receiver, never via POST /jobs. The handler
	// is a follow-up task; until it ships the webhook must keep its enqueue
	// switch off (the dispatcher terminally fails unknown job types).
	JobTypeProviderActivityFetch = "provider_activity_fetch"
	// JobTypeWxpayOrderClose sweeps overdue pending_payment redemption orders
	// (devops#904): closes each upstream via WeChat Pay and refunds the
	// points as one adjust ledger row + balance credit. A system job (no
	// subject user): internal-only, driven by the worker's in-process ticker;
	// the registration keeps it operator-triggerable via the internal jobs
	// API. No-op when the payment module is unconfigured.
	JobTypeWxpayOrderClose = "wxpay_order_close"
	// JobTypeOnboardingRecentSync executes one first-sync session's recent
	// stage (devops#1006, epic devops#1004 T02): it reads the session's work
	// items (90-day activities / 28-day health windows) and their fetch
	// credentials, fetches the missing ranges and reports the StageResult
	// coverage contract. Created exclusively by the session dispatch path
	// (never user-initiable), deduplicated by a stable idempotency key. The
	// Garmin executor ships with devops#1007 (T03); the COROS executor is the
	// T04 follow-up — until workers carry both, the rollout switch
	// (api.features.onboarding-sync-session) must stay OFF (a non-Garmin
	// session dispatched to a T03-only worker fails with an explicit
	// permanent error, mirroring the webhook's enqueue gate).
	JobTypeOnboardingRecentSync = "onboarding_recent_sync"
	// JobTypeOnboardingRecentAnalysis executes one first-sync session's
	// recent-analysis stage (devops#1009, epic devops#1004 T05): it reuses the
	// canonical calibration/compute/ability handlers in-process over the
	// recently synced window, tops the raw window up to the analysis as-of day
	// across midnight, publishes the per-domain result row with its true
	// as-of/input fingerprint, and reports the StageResult coverage contract.
	// Created exclusively by the session sweep's advance/refresh passes (never
	// user-initiable), deduplicated by a stable idempotency key.
	JobTypeOnboardingRecentAnalysis = "onboarding_recent_analysis"
	// JobTypeHistoricalCalibrationRecompute executes the explicit
	// historical-calibration recompute run (devops#1011, epic devops#1004 T07):
	// an independent, auditable, chunk-resumable per-day baseline build over
	// the 365-day target window ending at the run's declared analysis as-of
	// day, with event cutoff, evidence-honest per-day outcomes and pinned
	// binding/data/policy revisions. Operator-dispatched via the internal jobs
	// API (never user-initiable) and gated by the
	// runtime.historical-recompute.enabled rollout flag (DEFAULT OFF): the
	// spec authorizes developing the capability, not running production
	// backfills. Not a pipeline step — it must stay out of ordinary sync,
	// calibration and listener paths.
	JobTypeHistoricalCalibrationRecompute = "historical_calibration_recompute"
	// JobTypeHistoricalMetricsRecompute executes the explicit
	// historical-metrics recompute run (devops#1012, epic devops#1004 T08):
	// the staged, chunk-resumable rebuild of the historical DERIVED metrics
	// (per-activity load/classification/zones, daily PMC from an explainable
	// seed, full-history PBs, per-activity L1) over the 365-day window whose
	// calibration baseline a completed historical_calibration_recompute run
	// froze, followed by the one-transaction publication and the separate
	// as-of-day four-layer ability refresh. Operator-dispatched via the
	// internal jobs API (never user-initiable) and gated by the
	// runtime.historical-metrics-recompute.enabled rollout flag (DEFAULT
	// OFF). Not a pipeline step — it must stay out of ordinary sync,
	// compute and listener paths.
	JobTypeHistoricalMetricsRecompute = "historical_metrics_recompute"
)

// Pipeline names (ADR 0020). onboarding and data_sync are fronted by
// POST /api/{user}/sync, which picks by mode; race_calendar_sync is an
// internal system pipeline started by the daily cron workflow.
const (
	// PipelineOnboarding is the full path: watch_sync(full) -> optional
	// race_detection -> calibration -> compute(full). New-user onboarding and
	// any explicit full resync.
	PipelineOnboarding = "onboarding"
	// PipelineDataSync is the ongoing incremental path: watch_sync(incremental)
	// -> optional race_detection -> calibration -> compute(incremental). The
	// baseline refresh runs on every sync (devops#921), keeping the snapshot
	// at most one sync stale instead of one week.
	PipelineDataSync = "data_sync"
	// PipelineRaceCalendar mirrors the World Athletics label-road-races
	// calendar into race_calendar. Internal-only (system run, no subject user);
	// the daily cron workflow starts it via POST /pipelines.
	PipelineRaceCalendar = "race_calendar_sync"
	// PipelineChinaAthRaceCalendar mirrors the 中国田协 competition catalogue
	// into race_calendar. Internal-only (system run, no subject user); the
	// daily cron workflow starts it via POST /pipelines.
	PipelineChinaAthRaceCalendar = "chinaath_race_calendar_sync"
	// PipelineHomeCityRecompute refreshes every user's resident-city snapshot.
	// Internal-only (system run, no subject user); the weekly cron workflow
	// starts it via POST /pipelines.
	PipelineHomeCityRecompute = "homecity_recompute"
)

// JobSpec is one known job type and whether end users may enqueue it directly.
// Description, InputSchema (JSON Schema for the job's InputJSON) and ExampleInput
// are documentation surfaced by the API's GET /jobs discovery endpoint.
type JobSpec struct {
	Type          string
	UserInitiable bool
	Description   string
	InputSchema   json.RawMessage
	ExampleInput  json.RawMessage
}

// PipelineSpec is one known pipeline (its linear step definition) and whether
// end users may start it. Description/InputSchema/ExampleInput document it for
// the API's GET /pipelines discovery endpoint.
type PipelineSpec struct {
	Def           pipeline.Def
	UserInitiable bool
	Description   string
	InputSchema   json.RawMessage
	ExampleInput  json.RawMessage
}

// Jobs returns every job type the API accepts. Unknown types are rejected 400.
func Jobs() []JobSpec {
	return []JobSpec{
		{
			Type:          JobTypeHello,
			UserInitiable: false,
			Description:   "Deploy smoke handler: echoes the input back in result_json. Internal-only.",
			InputSchema:   json.RawMessage(`{"type":"object","description":"Arbitrary JSON; echoed back verbatim in result_json.","additionalProperties":true}`),
			ExampleInput:  json.RawMessage(`{"message":"hello world"}`),
		},
		{
			Type:          JobTypeWxpayOrderClose,
			UserInitiable: false,
			Description:   "Close overdue pending_payment redemption orders (shipping fee unpaid for 30+ minutes) and refund their points as an adjust ledger row. Idempotent; skips orders whose upstream close fails (e.g. already paid). Internal-only; the worker ticker drives it.",
			InputSchema:   json.RawMessage(`{"type":"object","description":"No input fields; sweeps every expired pending_payment order.","additionalProperties":false}`),
			ExampleInput:  json.RawMessage(`{}`),
		},
		{
			Type:          JobTypeWatchSync,
			UserInitiable: true,
			Description:   "Sync one user's watch data (activities + health) from their linked provider. user_id is the subject athlete; the input body is optional.",
			InputSchema:   json.RawMessage(`{"type":"object","properties":{"mode":{"type":"string","enum":["full","incremental"],"default":"full","description":"Sync mode."},"content":{"type":"string","enum":["all","activities","health"],"default":"all","description":"Which data to sync."},"limit":{"type":"integer","minimum":0,"default":0,"description":"Max items to sync; 0 means unlimited."}},"additionalProperties":false}`),
			ExampleInput:  json.RawMessage(`{"mode":"incremental","content":"activities","limit":50}`),
		},
		{
			Type:          JobTypeCalibration,
			UserInitiable: false,
			Description:   "Compute the 180-day athlete baseline (HRmax/LTHR/threshold pace/RHR/critical power + zones) from synced data and upsert the same-day snapshot + zones. A step of both the onboarding and data_sync pipelines (every sync since devops#921); operates on the job's user_id (subject UUID). Empty-run gate (devops#931): mode=incremental with no new label_ids skips the recompute (status=skipped_no_new_data, pointing at the existing same-day snapshot) — at most one full recompute per Shanghai day; health_dates re-delivery does not count (providers re-write the whole health window every pull); mode=full and standalone runs without a mode always recompute. Internal-only.",
			InputSchema:   json.RawMessage(`{"type":"object","description":"No required fields; operates on the job's user_id (subject UUID). As a pipeline step it receives the run input plus the previous step's label_ids/health_dates, which it echoes for the next step.","properties":{"mode":{"type":"string"},"label_ids":{"type":"array","items":{"type":"string"}},"health_dates":{"type":"array","items":{"type":"string"}}},"additionalProperties":true}`),
			ExampleInput:  json.RawMessage(`{}`),
		},
		{
			Type:          JobTypeRaceDetection,
			UserInitiable: false,
			Description:   "Classify newly synced outdoor/track half-marathon and marathon distance candidates and persist confirmed activity references. Internal optional pipeline step.",
			InputSchema:   json.RawMessage(`{"type":"object","properties":{"mode":{"type":"string"},"label_ids":{"type":"array","items":{"type":"string"}}},"additionalProperties":true}`),
			ExampleInput:  json.RawMessage(`{"mode":"incremental","label_ids":["a1b2"]}`),
		},
		{
			Type:          JobTypeRaceDetectionBackfill,
			UserInitiable: false,
			Description:   "One-time all-history race detection backfill for one athlete. Skips activities already referenced by races. Internal-only.",
			InputSchema:   json.RawMessage(`{"type":"object","additionalProperties":false}`),
			ExampleInput:  json.RawMessage(`{}`),
		},
		{
			Type:          JobTypeRouteThumbnails,
			UserInitiable: false,
			Description:   "Deprecated no-op (devops#829): the PNG rendering pipeline is retired — the worker logs a deprecation warning, echoes label_ids through and reports skipped without doing anything. Retained one version so in-flight pipeline runs and stale triggers dispatch cleanly; remove with the next contract-cleanup pass. Internal-only.",
			InputSchema:   json.RawMessage(`{"type":"object","additionalProperties":false}`),
			ExampleInput:  json.RawMessage(`{}`),
		},
		{
			Type:          JobTypeRouteShapes,
			UserInitiable: false,
			Description:   "Fill the subject athlete's route_thumb_json shape column for activities that have GPS but no stored shape: read the timeseries, reduce the trace into the version-2 multi-stroke shape and persist it in the versioned serialization (devops#1037). No PNG is rendered and COS is not touched (devops#829). Only activities still missing their shape are selected — stale-version rows wait for the operator-triggered recompute — so the step is a cheap no-op on a routine sync. Internal optional pipeline step.",
			InputSchema:   json.RawMessage(`{"type":"object","properties":{"label_ids":{"type":"array","items":{"type":"string"},"description":"The sync's threaded batch, echoed through to the downstream ability step."}},"additionalProperties":true}`),
			ExampleInput:  json.RawMessage(`{"label_ids":["a1b2"]}`),
		},
		{
			Type:          JobTypeRouteThumbnailsShapeBackfill,
			UserInitiable: false,
			Description:   "Compute-only shape recompute (devops#830, version-scoped in devops#1037) for one athlete: recomputes the route_thumb_json of every activity whose stored shape is missing or older than the current algorithm version, optionally narrowed to a Shanghai-date window, without rendering PNGs or touching COS. Idempotent — recomputed rows carry the current version and drop out of the candidate set, so a rerun over the same window is a no-op. An empty payload (no input or {}) is the explicit full recompute. The payload is checked before anything is read or written: a malformed date, a reversed window (date_from later than date_to) and unknown input keys are all rejected as a permanent bad_payload. Internal-only; production recompute stays operator-triggered.",
			InputSchema:   json.RawMessage(`{"type":"object","description":"Optional Shanghai-date window narrowing the recompute; an empty payload ({}) recomputes the athlete's whole stale set. A malformed date, a reversed window (date_from later than date_to) or an unknown key is rejected as a permanent bad_payload before anything is read or written.","properties":{"date_from":{"type":"string","description":"Shanghai YYYY-MM-DD lower bound on the activity date; omit for no bound. Must not be after date_to."},"date_to":{"type":"string","description":"Shanghai YYYY-MM-DD upper bound on the activity date; omit for no bound."}},"additionalProperties":false}`),
			ExampleInput:  json.RawMessage(`{"date_from":"2026-10-01","date_to":"2026-11-30"}`),
		},
		{
			Type:          JobTypeCompute,
			UserInitiable: false,
			Description:   "Derive per-activity training load, daily PMC (CTL/ATL/Form) and personal bests from synced data and the latest calibration snapshot. Mode-aware: full recomputes the window; incremental only touches this sync's new activities (label_ids). Internal-only.",
			InputSchema:   json.RawMessage(`{"type":"object","properties":{"mode":{"type":"string","enum":["full","incremental"],"default":"full"},"label_ids":{"type":"array","items":{"type":"string"},"description":"Incremental only: the activities this sync produced."}},"additionalProperties":true}`),
			ExampleInput:  json.RawMessage(`{"mode":"incremental","label_ids":["a1b2"]}`),
		},
		{
			Type:          JobTypeOnboardingRecentAnalysis,
			UserInitiable: false,
			Description:   "Execute one first-sync session's recent-analysis stage (devops#1009, epic devops#1004 T05): tops the recent raw window up to the analysis as-of day across midnight (through the onboarding_recent_sync executor), then reuses the canonical calibration/compute/ability handlers in-process and publishes the per-domain result row (as-of day, input fingerprint, coverage, stale/refresh). Analysis readiness is independent of raw; missing historical calibration keeps load/zones/L1 explicitly unavailable. Internal-only: created exclusively by the onboarding-sync sweep's advance/refresh passes, deduplicated by a stable idempotency key.",
			InputSchema:   json.RawMessage(`{"type":"object","properties":{"session_id":{"type":"string","format":"uuid"},"stage":{"type":"string","enum":["recent_analysis"]}},"required":["session_id","stage"],"additionalProperties":false}`),
			ExampleInput:  json.RawMessage(`{"session_id":"00000000-0000-0000-0000-000000000000","stage":"recent_analysis"}`),
		},
		{
			Type:          JobTypeHistoricalCalibrationRecompute,
			UserInitiable: false,
			Description:   "Execute the explicit historical-calibration recompute run (devops#1011, devops#1103, epic devops#1004 T07): builds/verifies the per-day canonical calibration snapshots over the 365-day target window ending at the declared analysis as-of day, with each day's event cutoff (activities [day-180,day], health [day-89,day]), honest per-day evidence outcomes (ready/partial/unavailable), a pinned binding/data/policy revision fence that supersedes the run on any change, one worker that reuses the v3 per-activity evidence in a rolling window and commits snapshots, zones, ledger and checkpoint together every 30 target days, and a frozen bundle fingerprint at final publication. A request creates-or-merges the user's single active run; a continuation resumes its run from the first unsettled day. Internal-only (internal jobs API or opt-in onboarding sweep) and gated by runtime.historical-recompute.enabled, DEFAULT OFF.",
			InputSchema:   json.RawMessage(`{"type":"object","properties":{"request":{"type":"boolean","description":"Explicit operator request: resolves current revisions and create-or-merges the user's active run."},"as_of_day":{"type":"string","format":"date","description":"Analysis as-of day the 365-day target window ends on. Defaults to the current Shanghai day."},"run_id":{"type":"string","format":"uuid","description":"Continuation only: the run to resume from its first unsettled day. Set by the onboarding sweep's recovery, not by callers."},"chunk_seq":{"type":"integer","description":"Continuation only: the run's execution generation the continuation was dispatched for."}},"additionalProperties":false}`),
			ExampleInput:  json.RawMessage(`{"request":true,"as_of_day":"2026-11-17"}`),
		},
		{
			Type:          JobTypeHistoricalMetricsRecompute,
			UserInitiable: false,
			Description:   "Execute the explicit historical-metrics recompute run (devops#1012, epic devops#1004 T08): consumes the newest frozen historical-calibration bundle (a completed historical_calibration_recompute run) as one consistent baseline and rebuilds the historical DERIVED metrics over its 365-day window — per-activity load/classification/zones in 20-activity chunks, the daily PMC chain in 30-day chunks from an explainable seed (frozen/legacy prior row or explicit zero anchor), the full-history PB set in 20-activity chunks, then per-activity L1 — all STAGED under the run's pinned binding/data/policy revisions so ordinary API/Coach reads keep the previous consistent results until the final one-transaction publication (fence re-verified), after which the as-of day's four-layer ability is refreshed separately. Missing day baselines stage honest skip markers (existing rows preserved) and the run terminalizes completed_with_gaps; any pinned-revision change supersedes the run and old chunks refuse to publish. A request creates-or-merges the user's single active run; continuations are chained jobs under stable idempotency keys. Internal-only (internal jobs API or opt-in onboarding sweep) and gated by runtime.historical-metrics-recompute.enabled, DEFAULT OFF.",
			InputSchema:   json.RawMessage(`{"type":"object","properties":{"request":{"type":"boolean","description":"Explicit operator request: resolves current revisions plus the newest frozen calibration bundle and create-or-merges the user's active run."},"as_of_day":{"type":"string","format":"date","description":"Analysis as-of day the 365-day target window ends on and the ability-refresh anchor. Defaults to the current Shanghai day."},"run_id":{"type":"string","format":"uuid","description":"Continuation only: the run a chained chunk advances. Set by the executor, not by callers."},"chunk_seq":{"type":"integer","description":"Continuation only: the chunk sequence the chained job advances."}},"additionalProperties":false}`),
			ExampleInput:  json.RawMessage(`{"request":true,"as_of_day":"2026-11-17"}`),
		},
		{
			Type:          JobTypeAbility,
			UserInitiable: false,
			Description:   "Compute + persist the 4-layer ability snapshot (L1 quality / L2 freshness / L3 six dimensions / L4 composite + marathon/half estimates) for the subject athlete, and persist each batch activity's L1 row (label_ids the pipeline threaded through, else the anchor day's activities; ultra-short ones under 1.5 km AND 10 min are skipped). Mode-aware: full computes the current Shanghai day; backfill seeds the last `days` days; backfill_l1 fills missing per-activity L1 rows over the whole history without recomputing snapshots. Internal-only.",
			InputSchema:   json.RawMessage(`{"type":"object","properties":{"mode":{"type":"string","enum":["full","backfill","backfill_l1"],"default":"full"},"days":{"type":"integer","minimum":1,"maximum":365},"ref_date":{"type":"string","format":"date"},"label_ids":{"type":"array","items":{"type":"string"},"description":"The activities this sync produced (pipeline-threaded); without it the L1 batch is the anchor day's activities."}},"additionalProperties":false}`),
			ExampleInput:  json.RawMessage(`{"mode":"backfill","days":180}`),
		},
		{
			Type:          JobTypeUserCalibration,
			UserInitiable: false,
			Description:   "Single-user evolved-v4 closed loop (#999): publish runs the evolved estimator for the job's user and, when the estimate is a declared estimation state (prior_dominated/stale included; unavailable or non-finite refused), writes the pinned (v4, revision) snapshot + zones and activates the per-user override in one transaction — the global policy and every other user never change. revoke deactivates the override (restores the global selection; derived rows are NOT rolled back). recompute refreshes the effective calibration and rebuilds the derived rows (load/zones/PMC/ability) for the last `days` days under the currently effective selection, seeded at the window edge — today's thresholds never backfill history and formal training plans are never touched. Internal-only: an authorized operator enqueues it explicitly (three-gate discipline; not part of any pipeline).",
			InputSchema:   json.RawMessage(`{"type":"object","required":["action"],"properties":{"action":{"type":"string","enum":["publish","revoke","recompute"],"description":"Closed-loop step to run for the job's user_id."},"as_of_day":{"type":"string","format":"date","description":"Shanghai anchor day; defaults to today."},"days":{"type":"integer","minimum":1,"maximum":365,"default":30,"description":"recompute window."},"actor":{"type":"string","maxLength":191,"description":"Audit: who authorized this operation."},"note":{"type":"string","maxLength":512,"description":"Audit: why."}},"additionalProperties":false}`),
			ExampleInput:  json.RawMessage(`{"action":"publish","actor":"operator","note":"single-user trial authorization"}`),
		},
		{
			Type:          JobTypeRaceCalendar,
			UserInitiable: false,
			Description:   "Mirror the World Athletics label-road-races calendar into the race_calendar table (source 国际田联), parsing the upstream venue into country/province/city (Chinese cities mapped to Chinese names). Dedups against Chinese rows: a CHN listing whose (race_date, city) uniquely matches an existing 中国田协/manual row is not written; its label tier is applied to that row's wa_label instead, so one race is one row. System job (no subject user). Years come from the input {\"years\":[...]}, else the configured defaults, else the current Shanghai year. endpoint/api_key in the input (threaded from the fetch_wa_api_key step) override the configured client credentials. Internal-only; the daily cron workflow starts it via the race_calendar_sync pipeline.",
			InputSchema:   json.RawMessage(`{"type":"object","properties":{"years":{"type":"array","items":{"type":"string"},"description":"World Athletics seasons (calendar years) to fetch. Empty uses the configured defaults / current Shanghai year."},"endpoint":{"type":"string","description":"Discovered GraphQL endpoint (from fetch_wa_api_key)."},"api_key":{"type":"string","description":"Discovered GraphQL API key (from fetch_wa_api_key)."}},"additionalProperties":false}`),
			ExampleInput:  json.RawMessage(`{"years":["2026"]}`),
		},
		{
			Type:          JobTypeFetchWAAPIKey,
			UserInitiable: false,
			Description:   "Discover the current World Athletics AppSync endpoint + API key from the site's JS bundle and verify it authenticates, returning {\"endpoint\":...,\"api_key\":...} for the calendar step. Optional internal pipeline step: on failure the calendar step falls back to the configured key.",
			InputSchema:   json.RawMessage(`{"type":"object","additionalProperties":false}`),
			ExampleInput:  json.RawMessage(`{}`),
		},
		{
			Type:          JobTypeChinaAthRaceCalendar,
			UserInitiable: false,
			Description:   "Mirror the 中国田协 competition catalogue into the race_calendar table (source 中国田协): the Chinese race name fills name/name_cn, the \"省/市/区\" address splits into province/city, the grade becomes the label, and the race items map onto the shared race-types vocabulary. System job (no subject user). Years come from the input {\"years\":[...]}, else the configured defaults, else the current and next Shanghai years. Internal-only; the daily cron workflow starts it via the chinaath_race_calendar_sync pipeline.",
			InputSchema:   json.RawMessage(`{"type":"object","properties":{"years":{"type":"array","items":{"type":"string"},"description":"Calendar years to mirror. Empty uses the configured defaults / current and next Shanghai years."}},"additionalProperties":false}`),
			ExampleInput:  json.RawMessage(`{"years":["2026"]}`),
		},
		{
			Type:          JobTypeHomeCityRecompute,
			UserInitiable: false,
			Description:   "Recompute every user's resident city from activity GPS starts + watch-named activity cities (time-weighted voting with training-camp exclusion and a relocation gate) and upsert user_home_city, appending a user_home_city_history row when a user's city changes (new/relocated/drift/cleared). Idempotent full scan; per-user failures skip and count rather than fail the run. System job (no subject user). Internal-only; the weekly cron workflow starts it via the homecity_recompute pipeline.",
			InputSchema:   json.RawMessage(`{"type":"object","additionalProperties":false}`),
			ExampleInput:  json.RawMessage(`{}`),
		},
		{
			Type:          JobTypeProviderActivityFetch,
			UserInitiable: false,
			Description:   "Fetch one watch-provider activity's full data (FIT download first, open-platform pull on fallback) for an event recorded by the webhook push receiver. Input points at the provider_events row holding the raw push payload. Created exclusively by the webhook receiver (devops#287); not user-initiable.",
			InputSchema:   json.RawMessage(`{"type":"object","required":["event_id"],"properties":{"event_id":{"type":"integer","description":"provider_events primary key the job reads its payload from"}},"additionalProperties":false}`),
			ExampleInput:  json.RawMessage(`{"event_id":1}`),
		},
		{
			Type:          JobTypeOnboardingRecentSync,
			UserInitiable: false,
			Description:   "Execute one first-sync session stage (devops#1006, epic devops#1004 T02 + T06 devops#1010): run the session's stage work items — recent_raw (90-day activities / 28-day health / dashboard, Shanghai natural days), extended_raw (180-day activities / 90-day health), historical_raw (all accessible activities; Garmin health up to 365 days — COROS declares only what its batch returns) or auxiliary (race detection + route shapes as independent retryable tasks) — reusing done items' complete-fetch credentials, recording gaps honestly, and returning the StageResult coverage contract the reconcile sweep persists. The backfill stages are CHUNKED: one job run fetches at most ~20 activity details or walks ~7 health days, persists a resume checkpoint and reports in_progress; the sweep requeues the next chunk after the dispatch grace, so the per-user lease is yielded between chunks and recent stages / new trainings / webhooks jump the queue. The recent executors shipped with T03/T04 (devops#1007/#1008); the chunked backfill + stage chain with T06 (devops#1010: existence-skipping historical walks that never stop at stored rows, day-boundary checkpoints, full-list completion reconciliation, storage-derived coverage so a chunk can never fake completion). Both providers implement provider.RecentSyncer + provider.BackfillSyncer; a provider without the contract fails the job permanently as provider_not_capable, and the api.features.onboarding-sync-session rollout switch stays off until operators open it per cohort.",
			InputSchema:   json.RawMessage(`{"type":"object","required":["session_id","stage"],"properties":{"session_id":{"type":"string","description":"onboarding_sync_sessions row the stage belongs to"},"stage":{"type":"string","description":"stage name: recent_raw | extended_raw | historical_raw | auxiliary"}},"additionalProperties":false}`),
			ExampleInput:  json.RawMessage(`{"session_id":"00000000-0000-0000-0000-000000000000","stage":"historical_raw"}`),
		},
	}
}

// Pipelines returns every pipeline the API can start. Both are fronted by POST
// /api/{user}/sync (which picks by mode) and are user-initiable — a browser/app
// triggers a run for its own user_id (the subject; ADR 0012 / 0020). Their step
// job types MUST be registered as handlers in cmd/worker. The run-level input
// {mode,content,limit} is threaded into each step (the sync step reads mode;
// race_detection, calibration, and compute read mode + the upstream
// label_ids/health_dates).
func Pipelines() []PipelineSpec {
	syncInputSchema := json.RawMessage(`{"type":"object","properties":{"mode":{"type":"string","enum":["full","incremental"]},"content":{"type":"string","enum":["all","activities","health"]},"limit":{"type":"integer","minimum":0}},"additionalProperties":false}`)
	return []PipelineSpec{
		{
			Def: pipeline.Def{
				Name: PipelineOnboarding,
				Steps: []pipeline.StepDef{
					{Name: "sync", JobType: JobTypeWatchSync},
					{Name: "race_detection", JobType: JobTypeRaceDetection, ContinueOnFailure: true},
					{Name: "calibration", JobType: JobTypeCalibration},
					{Name: "compute", JobType: JobTypeCompute},
					{Name: "route_shapes", JobType: JobTypeRouteShapes, ContinueOnFailure: true},
					{Name: "ability", JobType: JobTypeAbility, ContinueOnFailure: true},
				},
			},
			UserInitiable: true,
			Description:   "Full path (new-user onboarding or explicit full resync): a full watch sync, optional race detection, the athlete baseline, a full load/PMC/PB compute, then route shapes (route_thumb_json). Race-detection and shape failures remain visible on their steps but do not fail the pipeline. The run's user_id is the subject athlete.",
			InputSchema:   syncInputSchema,
			ExampleInput:  json.RawMessage(`{"mode":"full"}`),
		},
		{
			Def: pipeline.Def{
				Name: PipelineDataSync,
				Steps: []pipeline.StepDef{
					{Name: "sync", JobType: JobTypeWatchSync},
					{Name: "race_detection", JobType: JobTypeRaceDetection, ContinueOnFailure: true},
					{Name: "calibration", JobType: JobTypeCalibration, ContinueOnFailure: true},
					{Name: "compute", JobType: JobTypeCompute},
					{Name: "route_shapes", JobType: JobTypeRouteShapes, ContinueOnFailure: true},
					{Name: "ability", JobType: JobTypeAbility, ContinueOnFailure: true},
				},
			},
			UserInitiable: true,
			Description:   "Ongoing incremental path: an incremental watch sync, optional race detection, an athlete-baseline refresh (devops#921) so every sync leaves a same-day calibration snapshot for compute/ability/coach reads, an incremental compute over only this sync's new activities, then route shapes for activities still missing their route_thumb_json. Race-detection, calibration, and shape failures remain visible on their steps but do not fail the pipeline — compute falls back to the latest existing snapshot. The run's user_id is the subject athlete.",
			InputSchema:   syncInputSchema,
			ExampleInput:  json.RawMessage(`{"mode":"incremental"}`),
		},
		{
			Def: pipeline.Def{
				Name: PipelineRaceCalendar,
				Steps: []pipeline.StepDef{
					{Name: "fetch_key", JobType: JobTypeFetchWAAPIKey, ContinueOnFailure: true},
					{Name: "fetch", JobType: JobTypeRaceCalendar},
				},
			},
			UserInitiable: false,
			Description:   "Internal system pipeline (no subject user): discover the current World Athletics AppSync endpoint + API key from the site bundle (optional step — a failure falls back to the configured key), then fetch one or more label-road-races calendar years and mirror them into the race_calendar table (source 国际田联). CHN listings matching an existing Chinese row on (race_date, city) are deduped away and their label tier lands on that row, so one race is one row. Started by the daily cron workflow via POST /pipelines; the optional input {\"years\":[...]} overrides which years to fetch.",
			InputSchema:   json.RawMessage(`{"type":"object","properties":{"years":{"type":"array","items":{"type":"string"}}},"additionalProperties":false}`),
			ExampleInput:  json.RawMessage(`{"years":["2026"]}`),
		},
		{
			Def: pipeline.Def{
				Name: PipelineChinaAthRaceCalendar,
				Steps: []pipeline.StepDef{
					{Name: "fetch", JobType: JobTypeChinaAthRaceCalendar},
				},
			},
			UserInitiable: false,
			Description:   "Internal system pipeline (no subject user): fetch the full 中国田协 competition catalogue (no credentials needed, years filtered in memory) and mirror the requested years into the race_calendar table (source 中国田协). Started by the daily cron workflow via POST /pipelines; the optional input {\"years\":[...]} overrides which years to mirror.",
			InputSchema:   json.RawMessage(`{"type":"object","properties":{"years":{"type":"array","items":{"type":"string"}}},"additionalProperties":false}`),
			ExampleInput:  json.RawMessage(`{"years":["2026"]}`),
		},
		{
			Def: pipeline.Def{
				Name: PipelineHomeCityRecompute,
				Steps: []pipeline.StepDef{
					{Name: "recompute", JobType: JobTypeHomeCityRecompute},
				},
			},
			UserInitiable: false,
			Description:   "Internal system pipeline (no subject user): recompute every user's resident city from their activity signals (GPS starts + watch-named cities) and refresh the user_home_city snapshot, recording city changes in user_home_city_history. Idempotent; started weekly by the cron workflow via POST /pipelines (also manually via workflow_dispatch).",
			InputSchema:   json.RawMessage(`{"type":"object","additionalProperties":false}`),
			ExampleInput:  json.RawMessage(`{}`),
		},
	}
}

// JobUserInitiable maps job type -> whether a user may create it. Types absent
// from the map are unknown (reject 400).
func JobUserInitiable() map[string]bool {
	out := make(map[string]bool, len(Jobs()))
	for _, s := range Jobs() {
		out[s.Type] = s.UserInitiable
	}
	return out
}

// PipelineUserInitiable maps pipeline name -> whether a user may start it.
func PipelineUserInitiable() map[string]bool {
	specs := Pipelines()
	out := make(map[string]bool, len(specs))
	for _, s := range specs {
		out[s.Def.Name] = s.UserInitiable
	}
	return out
}

// PipelineRegistry builds a pipeline.Registry from the catalog's pipeline
// definitions, for the API's orchestrator.
func PipelineRegistry() *pipeline.Registry {
	reg := pipeline.NewRegistry()
	for _, s := range Pipelines() {
		reg.MustRegister(s.Def)
	}
	return reg
}
