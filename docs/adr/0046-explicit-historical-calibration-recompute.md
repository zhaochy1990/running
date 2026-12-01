# ADR 0046: Explicit historical calibration recompute — capability boundary

Status: accepted for engineering implementation; execution stays default-off (extends ADR 0045, epic
devops#1004 T07 / devops#1011, speed-up devops#1103).

## What is implemented

An independent, auditable, operator-dispatched job type
`historical_calibration_recompute` plus two tables
(`historical_recompute_runs`, `historical_recompute_days`). Every run row
explicitly declares its `analysis_as_of_day`, the 365-day target window
(asOf-364 .. asOf) and its PINNED input revisions: watch binding revision,
calibration policy version + revision, and an input fingerprint hashed over
the run's whole evidence window (the earliest target day's 180-day activity
reach) via the same digest the onboarding analysis uses. Dispatch comes from the internal jobs API or the opt-in first-sync sweep
(devops#1060). See the [deployment runbook](../deployment.md#首次同步后的历史重算).

Per target day D, the day is estimated through the canonical v3 estimate over
the activities of [D-180, D] and the daily-health rows of [D-89, D] (the
estimator's own as-of windows; the evidence probe that decides whether a day
has anything to estimate at all counts running activities over [D-179, D])
and publishes under the SAME (user, as_of_date, version) natural key as the
ordinary same-day path — one algorithm, one table set. A day with zero
evidence in both windows records `unavailable`/`no_evidence` and writes NO
snapshot; evidence that yields no center records `partial` with the honest
nil-center snapshot. Neither is an error: they are ledger outcomes, never
retried as network faults. A same-day row whose persisted fingerprint already
matches the fresh result is recorded `verified_existing` (验证) instead of a
rebuild.

## Single worker and rolling evidence (devops#1103)

One job holds the run and walks the target window oldest-first. Instead of
reloading every day's 180-day window, the executor reuses the per-activity
sufficient statistics the daily sync's v3 delta update caches in
`running_calibration_v3_evidence` (same extraction, `V3EvidenceVersion` and
input-signature validation): the first window is loaded once, each following
day adds the evidence entering the window and drops the evidence expiring out
of it, and the day is fitted independently against its own window. Raw curves
and laps are read only when an activity's evidence is missing or its input
signature changed, so a run reads each curve at most once per content
version; a run that finds its evidence prepared reads none. Evidence persists
in MySQL, so it is reused across batches, workers and restarts, and the daily
sync's evidence prune never deletes a day an active run still reaches. Each
evidence load reads the activity rows, curve pointers and laps from one
repeatable-read view, as the daily sync's window does.

Every 30 target days the snapshots, both zone sets, the day ledger rows and
the checkpoint commit in ONE transaction under the run row lock. The
checkpoint only moves inside that commit; the ledger stays the authoritative
resume cursor. A worker that lost the run (crash, restart, lease expiry)
leaves everything up to its last committed batch intact, and any job that
resumes the run — its own retry or a takeover by another job — continues from
the first day without a ledger row; redelivery is idempotent and already
settled days are never rewritten. `last_job_id` is the run's commit token: a
job records itself as owner before it computes, and a batch offered by a job
that is no longer the owner is refused, so a zombie worker cannot write over
the takeover's progress. In the normal case the single job completes all 365
days; there are no chained chunk jobs.

## Visibility and the frozen bundle

Per-day snapshots are each individually consistent as-of their event cutoff,
so ordinary as-of reads stay honest at every intermediate point: a day either
has its fresh bundle, an older legal bundle, or an explicit
unavailable-historical gap — the derived-write gate of ADR 0045 still refuses
load/PMC when a load-window day lacks a bundle, so a half-finished run cannot
silently produce derived rows. At final publication the run freezes its whole
ledger into one `bundle_fingerprint` (sorted day|status|fingerprint triples)
stored with the pinned input revisions; the freeze verifies in the same
transaction that the ledger covers every target day, so an unfinished run is
never a consumable baseline. That frozen bundle — not the mutable
per-day rows — is the set marker downstream derived recompute steps
(per-activity load/classification/zones → PMC from an explainable seed or
explicit zero anchor → daily ability and L1, per ADR 0045's order) must
consume as one consistent baseline of a known vintage.

## Revision isolation

Immediately before every batch commits, and again at final publication, the
run re-verifies binding revision, policy revision and the data fingerprint
against current reality. Any change supersedes the run
(`binding_revision_changed` /
`policy_revision_changed` / `data_revision_changed`): old batches refuse to
publish and the terminal state records why. The claim is atomic
create-or-merge: at most one active run per user exists; a repeat request
under the same pinned revision merges into it (and merely observes while its
owning job is still live), while a request under a different revision
supersedes the active run first. Already-published per-day rows from a
superseded run remain legal as-of rows of the old revision; a fresh explicit
request rebuilds the window under the new one.

## Explicit boundaries (what this ADR does NOT authorize)

- Production execution. `runtime.historical-recompute.enabled` is DEFAULT
  OFF; a stray job on a flag-off worker fails permanently
  (`historical_recompute_disabled`). It gates execution. The separate onboarding dispatch flag admits eligible
  first-sync sessions after historical and auxiliary sync complete.
- Policy changes. The run never touches active/candidate selection: it writes
  v3-model per-day rows only. An active policy whose version is not the v3
  model is refused (`policy_active_version_not_supported`) — candidate and
  active-v4 historical writes have no authorized path (ADR 0045 gates).
- Derived recomputation. Load/zones/PMC/PB/ability historical recomputation
  and the `pending_explicit_recompute` user-facing surfacing are later
  tickets; this capability only prepares and freezes the calibration baseline
  they consume.
- Strict as-known replay. Event dates are the cutoff; the semantics remain
  `event_date_retrospective` (ADR 0045) — a day's baseline uses everything
  dated on or before it, including data that only became available later.

## Verification

Real isolated MySQL tests drive the executor end to end: event-date cutoff
(future health rows that WOULD move the estimator stay invisible), missing-
evidence honesty, one job freezing the whole window with every curve read
exactly once, a worker lost after a committed batch and a failed batch write
both resumed to the bundle an uninterrupted run produces, takeover fencing,
policy-bump and rebind supersede with publish refusal, merged dispatch, and
racing claims collapsing onto one run. A differential replay runs the shipped
per-day implementation (`compute.RunCalibrationAsOfDay`, kept as the
reference) and the single-worker executor on the same athlete from an
equivalent output state, cold and hot, and requires every day's snapshot
fields, zones, ledger outcome, source summary and fingerprint — and the
bundle fingerprint — to be identical; the same harness is the opt-in
real-data acceptance run of devops#1103.
