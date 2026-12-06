# Go `POST /api/{user}/sync`: async data-sync pipeline (sync + compute)

The browser's manual "sync now" pill calls Python's synchronous `POST /api/{user}/sync`, which holds the request open for the whole sync and returns `{success, output}`. We add the Go equivalent as an **async façade over a pipeline**: it starts a data-sync pipeline for the user and returns **202 `{run_id, pipeline_name}`**; the Web BFF/client polls `GET /api/pipelines/{run_id}`. It is the `/api/*`-shaped door the browser needs, since the path-preserving BFF (ADR 0017) proxies only `/api/*` and cannot reach Go's root-level `POST /jobs` / `POST /pipelines/{name}`.

**A sync is sync + compute, not just sync.** A watch sync only lands raw activity/health rows; the derived metrics (per-activity training load, daily PMC — CTL/ATL/Form — and personal bests) still need computing, which Python did in its post-sync hook. So `/api/{user}/sync` starts a pipeline, and `mode` picks which one:

- **`incremental`** (default): `data_sync` = `watch_sync(incremental)` → `race_detection` (optional) → `compute(incremental)`. Syncs only new activities, classifies only their HM/FM-distance candidates, and computes only those activities.
- **`full`**: `onboarding` = `watch_sync(full)` → `race_detection` (optional) → `calibration` → `compute(full)`. Re-syncs history on explicit request, classifies the synced HM/FM-distance candidates, recomputes the athlete baseline, and does a full compute.

Race detection is the independent ingestion module specified by ADR 0029. A
terminal failure remains visible on that step but does not fail the sync
pipeline; downstream deterministic work still runs and the pipeline can finish
`done`.

The user tier may sync only its own id (path `{user}` must equal the JWT `sub`, else 403); the internal tier may sync any user (path must be a UUID), collapsing Python's separate `/internal/sync` route into the same path.

**Build-only, not cut over.** The route-table entry is marked `goReady: true` but left `upstream: 'python'`. Go's compute writes the MySQL shadow store (ADR 0005) that no read endpoint consumes yet, so flipping now would make the pill "succeed" while the user's activities/health (still read from Python SQLite) don't change. The flip is a later step gated on the read endpoints migrating, and it also needs the pill to poll instead of await — so the cutover is not "just routing".

**Onboarding completion is implemented separately, and no longer requires a run.** `POST /api/{user}/sync` with `mode:"full"` starts the full-history `onboarding` pipeline and returns `run_id`; it does not alter onboarding completion state. The Web client polls that run through `GET /api/pipelines/{run_id}`. Completion itself is written by `POST /api/users/me/onboarding/complete` once the profile is saved. The endpoint requires `profile_ready` (ADR 0013) and accepts an optional completed manual full-sync `run_id`. When supplied, the API verifies caller, pipeline name, and terminal success. The finalizer never starts, resumes, or retries work, so a client that binds no watch simply completes without a run. `GET /api/users/me/sync-status` is legacy/read-only associated-run status and is not part of Web onboarding.

## The compute split (calibration vs compute)

The former single `onboarding_compute` job is split into two job types, because the derived metrics have different update cadences:

- **`calibration`** — the athlete baseline (HRmax / LTHR / threshold pace / RHR / critical power + zones) is a **180-day-window constant**, not a per-activity value. It cannot be computed "for the new activity"; it is recomputed over the window. The original design runs it in the explicit full-sync `onboarding` pipeline and queues it weekly through `weekly-running-calibration.yml`. The updates below record the current scheduling. `compute` **reads** the latest snapshot (single-source rule) rather than recomputing it.
- **`compute`** — per-activity training load + daily PMC + PBs, mode-aware:
  - **full**: recompute the window and replace-all.
  - **incremental**: per-activity load only for this sync's new `label_ids` (upsert by label); daily PMC seeded from the prior day's CTL/ATL and extended over `[earliest-new-day, today]`; PBs detected among the new activities and upserted only where they beat the existing best. This respects each metric's nature — per-activity metrics are truly incremental, the cumulative PMC continues from prior state, and the window baseline is out of scope here.

## Pipeline I/O threading

Pipelines gained a run-level `InputJSON` (persisted on `pipeline_runs`) that the orchestrator threads into every step, **merged with the previous step's `ResultJSON`** (run input wins on key conflict). This lets `mode` reach sync, race detection, and compute, and lets `watch_sync` hand its `label_ids` to incremental enrichment/compute. Race detection preserves those upstream fields in its successful result; if its optional step fails, the orchestrator passes its original input to the next step. In the full `onboarding` pipeline, the later `calibration` result sits between race detection and compute, so labels do not reach compute—which is fine because this sync uses full compute.

## Considered options

- **Synchronous façade** (block the request until the sync+compute finish, return Python's `{success, output}`): keeps the pill unchanged, but holds a public gin ingress open for the whole run and couples API latency to worker throughput — exactly the anti-pattern ADR 0012's async design avoids. Rejected.
- **Reuse `POST /jobs {type: watch_sync}` and drop the new endpoint**: the browser cannot reach `/jobs` through the path-preserving BFF, it exposes the generic infra endpoint to the browser tier, and (crucially) a bare `watch_sync` job does no post-sync compute. Rejected for the browser pill.
- **One `data_sync` pipeline with a mode-gated calibration step** (skip calibration when incremental): matches "one pipeline, two modes" but needs new conditional-step machinery in the orchestrator. Rejected in favour of two pipeline definitions behind one endpoint (the endpoint maps `mode` → pipeline name), which needs no new machinery and keeps `calibration` a real, independently-triggerable job.

## Consequences

- **Pipeline and onboarding state are distinct.** `pipeline_runs.status = done` records completion of that Run. `POST /api/users/me/onboarding/complete` records `user_onboarding.completed_at` once the profile is ready. A submitted `run_id` is optional and is verified when present.
- **Python's per-user sync lock is intentionally dropped.** Python serialized syncs per user via an in-process `threading.Lock` (`sqlite_writer.py`) because SQLite is single-writer and a concurrent sync errors hard. Go's work runs out-of-process in the worker with no partition affinity, so two runs for one user can overlap. This is safe (not prevented): writes are cursor-based upserts into MySQL, which tolerates concurrent writers, so overlap is idempotent — wasteful, not corrupting. True per-user serialization (partition→consumer affinity or a distributed lock) is a worker-layer follow-up.
- **Shared payload contract.** The `{mode, content, limit}` schema lives once in `internal/provider` (`SyncOptionsInput` + `ParseSyncOptions`), used by both the API edge (validate → 400) and the `watch_sync` handler.
- **The API stays decoupled from `internal/catalog`:** the `watch_sync` job-type name and the two pipeline names are injected via `Config` (`WatchSyncJobType`, `SyncPipelineFull`, `SyncPipelineIncremental`), not imported.
- **Deferred:** the weekly `calibration` trigger, and the incremental PMC's handling of far-backdated activities (an activity dated far in the past widens the recompute window, which is correct but larger than the common recent-activity case).

## Update (2026-11-09, devops#921): calibration runs on every data_sync

The incremental `data_sync` pipeline now includes a `calibration` step —
`watch_sync(incremental)` → `race_detection` (optional) → `calibration` →
`compute(incremental)` → route shapes → ability — with `ContinueOnFailure`: a
failed baseline refresh stays visible on its step while compute falls back to
the latest existing snapshot. The weekly standalone cadence
(`weekly-running-calibration.yml`) is deleted: every sync (the daily cron covers
all bound users) now leaves a same-day snapshot, making the weekly batch
redundant. The rejected "mode-gated calibration step" option above was about
*skipping* calibration when incremental; this update is the opposite trade —
calibration always runs (production median ~17s per user, I/O-bound over the
180-day window) because baseline freshness (thresholds/zones/VDOT for compute,
ability, and coach reads) beats the batching. One mechanical consequence: the
step result feeds the next step's input (`mergeStepInput`), so `calibration`
now echoes `health_dates` alongside `label_ids` — incremental compute turns
health dates into `rest_confirmed` rows and extends the PMC, and would noop on
a health-only sync without the echo.

## Update (2026-11-22) — incremental v3 baseline refresh

On incremental sync, v3 reads the current Shanghai-day window in canonical
activity order. It reuses per-run evidence in MySQL, rebuilding it when the
activity summary, verified blob identity, lap replacement, or evidence format
changes. The first incremental refresh fills missing evidence. Each later day
reapplies window expiry, recency weights, the current threshold-speed HR filter,
and the daily RHR window before publishing through the existing snapshot and
zone transaction. The same-day empty-sync gate still runs first. Explicit full
and historical recalibration continue to use the frozen full estimator.


## Update (devops#1194) — staged first sync

With the existing `sync_data_at_onboarding` capability enabled, watch login reserves an `onboarding_initial_sync` Run and its first Job in the same transaction as a new binding. `POST /api/users/me/onboarding/sync` finds or creates the same Run by binding revision. The initial Run completes after publishing the recent raw import result and starts the linked `onboarding_backfill` Run. Backfill owns older data ingestion, auxiliary steps, and historical recompute.

`GET /api/users/me/onboarding/sync` projects both Runs and their independent coverage and analysis outcomes. Its compatibility field `session_id` carries the initial Run ID. The profile response's `features.onboarding_sync_session` field derives from `sync_data_at_onboarding`. A retry uses the failed step in the current Run and its saved checkpoint. The manual full and incremental `/sync` modes retain their routes, pipeline names, and effects. Profile-only finalization and optional manual full-run verification remain available.
