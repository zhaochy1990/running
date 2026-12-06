// Subcommand `stride worker`: the async-job worker. It consumes pointer messages
// from RabbitMQ and dispatches them to registered handlers, persisting state in
// MySQL. This stays thin: load config, wire dependencies, run until a shutdown
// signal. All logic lives in internal/.
package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/spf13/cobra"
	"github.com/zhaochy1990/x/logger"
	"go.uber.org/zap"

	"github.com/zhaochy1990/stride/internal/catalog"
	"github.com/zhaochy1990/stride/internal/chinaath"
	"github.com/zhaochy1990/stride/internal/config"
	"github.com/zhaochy1990/stride/internal/cos"
	"github.com/zhaochy1990/stride/internal/handlers/chinaathcalendar"
	"github.com/zhaochy1990/stride/internal/handlers/competitioncalendar"
	"github.com/zhaochy1990/stride/internal/handlers/compute"
	"github.com/zhaochy1990/stride/internal/handlers/historicalcalibration"
	"github.com/zhaochy1990/stride/internal/handlers/historicalmetrics"
	"github.com/zhaochy1990/stride/internal/handlers/homecitysync"
	"github.com/zhaochy1990/stride/internal/handlers/onboardinganalysis"
	"github.com/zhaochy1990/stride/internal/handlers/onboardingrecent"
	racehandler "github.com/zhaochy1990/stride/internal/handlers/racedetection"
	"github.com/zhaochy1990/stride/internal/handlers/routethumbnails"
	"github.com/zhaochy1990/stride/internal/handlers/watchsync"
	"github.com/zhaochy1990/stride/internal/handlers/wxpayclose"
	"github.com/zhaochy1990/stride/internal/health"
	"github.com/zhaochy1990/stride/internal/job"
	"github.com/zhaochy1990/stride/internal/mq"
	"github.com/zhaochy1990/stride/internal/onboardingsync"
	"github.com/zhaochy1990/stride/internal/pipeline"
	"github.com/zhaochy1990/stride/internal/provider"
	"github.com/zhaochy1990/stride/internal/racedetection"
	"github.com/zhaochy1990/stride/internal/registry"
	"github.com/zhaochy1990/stride/internal/storage"
	"github.com/zhaochy1990/stride/internal/tsblob"
	"github.com/zhaochy1990/stride/internal/tsstore"
	"github.com/zhaochy1990/stride/internal/worldathletics"
	"github.com/zhaochy1990/stride/internal/wxpay"
)

// heartbeatInterval is how often the worker logs a liveness heartbeat with its
// running dispatch counters.
const heartbeatInterval = 30 * time.Second

// wxpaySweepInterval is how often the worker runs the shipping-fee timeout
// sweep (devops#904: a 30-minute order cutoff serviced at a 5-minute cadence
// leaves at most ~35 minutes of pending_payment parking).
const wxpaySweepInterval = 5 * time.Minute

// onboardingSweepInterval is how often the worker runs the first-sync session
// reconcile (devops#1006): re-enqueue crash-stranded stage dispatches after
// their 2-minute grace window and record terminal stage jobs, so the worst-case
// recovery latency is ~2.5 minutes.
const onboardingSweepInterval = 30 * time.Second

func newWorkerCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "worker",
		Short: "Run the async-job worker (consumes RabbitMQ, persists MySQL)",
		Args:  cobra.NoArgs,
		RunE: func(_ *cobra.Command, _ []string) error {
			return runWorker()
		},
	}
}

func runWorker() error {
	cfg := config.MustLoad()

	log := logger.MustGetLogger(&cfg.Logger)
	defer func() { _ = log.Sync() }()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	raceClassifier, err := newRaceClassifier(cfg.RaceDetection)
	if err != nil {
		return err
	}

	// Timeseries blob bucket (devops#784/#785). Constructed before the store
	// so it can be injected right after Open: every watch upsert dual-writes
	// its points blob from now on (Phase 1). Its explicit construction error
	// keeps a misconfigured deployment from limping up degraded (timeseries is
	// not a degradable extra).
	tsBlobStore, err := newTSBlobStore(cfg.TSBlob)
	if err != nil {
		return err
	}

	// World Athletics GraphQL client for the race_calendar_sync pipeline.
	waClient := worldathletics.New(worldathletics.Config{
		Endpoint: cfg.WorldAthletics.Endpoint,
		APIKey:   cfg.WorldAthletics.APIKey,
		Timeout:  cfg.WorldAthletics.Timeout,
	}).WithLogger(log)

	// 中国田协 competition-list client for the chinaath_race_calendar_sync
	// pipeline (public upstream, no credentials).
	caClient := chinaath.New(chinaath.Config{
		Endpoint: cfg.ChinaAth.Endpoint,
		Timeout:  cfg.ChinaAth.Timeout,
	}).WithLogger(log)

	// --- MySQL ---
	store, err := storage.Open(cfg.MySQL.DSN)
	if err != nil {
		return err
	}
	defer store.Close()
	// Phase 1 dual-write (devops#785): the blob backend goes in before any
	// sync can run, so upserts blob-first from the first delivery.
	store.SetTSBlobStore(tsBlobStore)
	if err := store.AutoMigrate(ctx); err != nil {
		return err
	}
	// Watch-domain tables (activities/health/credentials/cursor) for the sync handler.
	if err := store.AutoMigrateWatch(ctx); err != nil {
		return err
	}
	// race_calendar table written by the race_calendar_sync pipeline.
	if err := store.AutoMigrateRaceCalendar(ctx); err != nil {
		return err
	}
	// user_home_city tables written by the homecity_recompute pipeline.
	if err := store.AutoMigrateHomeCity(ctx); err != nil {
		return err
	}
	// point_redemptions/user_points/point_transactions are written by the
	// wxpay_order_close sweep (devops#904): the API migrates them for its
	// surface, the worker migrates them for the timeout sweep's writes.
	if err := store.AutoMigratePoints(ctx); err != nil {
		return err
	}
	// First-sync session tables (devops#1006): the worker's reconcile sweep
	// re-dispatches crash-stranded stages and records terminal outcomes, so
	// existing sessions keep advancing even after the creation switch is
	// turned back off (compat-worker semantics, epic devops#1004 rollout).
	if err := store.AutoMigrateOnboardingSync(ctx); err != nil {
		return err
	}
	// Explicit historical-calibration recompute run tables (devops#1011, epic
	// devops#1004 T07): the worker's executor is the only writer. The rollout
	// flag stays off by default — migrating the schema ships the capability
	// without authorizing any production backfill.
	if err := store.AutoMigrateHistoricalRecompute(ctx); err != nil {
		return err
	}
	// Explicit historical-metrics recompute tables (devops#1012, epic
	// devops#1004 T08): run rows + the staged artifact ledger. The worker's
	// executor is the only writer; the rollout flag stays off by default —
	// migrating the schema ships the capability without authorizing any
	// production backfill.
	if err := store.AutoMigrateHistoricalMetrics(ctx); err != nil {
		return err
	}

	// --- RabbitMQ ---
	// Backoff instead of fail-fast: a rabbitmq Recreate roll is a 15-30s
	// window, and exiting on it hands recovery to k8s crash-loop backoff
	// (10s..300s) — a brief broker blip would become minutes of downtime
	// (#493). SIGTERM during the backoff aborts via ctx and exits cleanly.
	conn, err := mq.DialWithRetry(ctx, cfg.AMQP.URL, log)
	if err != nil {
		if errors.Is(err, context.Canceled) {
			return nil // shutdown requested mid-retry — not a failure
		}
		return err
	}
	defer conn.Close()
	topo := mq.Topology{Work: cfg.Queues.Work, Retry: cfg.Queues.Retry, Poison: cfg.Queues.Poison}
	if err := conn.DeclareTopology(topo); err != nil {
		return err
	}
	pub, err := conn.NewPublisher(topo)
	if err != nil {
		return err
	}
	defer pub.Close()
	consumer, err := conn.NewConsumer(topo, cfg.Runtime.Prefetch, mq.WithConsumerLogger(log))
	if err != nil {
		return err
	}
	defer consumer.Close()

	// --- wiring ---
	enq := job.NewStoreEnqueuer(store.Jobs(), pub)
	// WeChat Pay client (devops#904) for the timeout-close sweep: nil while
	// the credentials are unconfigured — pending_payment orders cannot exist
	// without the module, so the sweep then runs as a no-op.
	var wxClient *wxpay.Client
	if cfg.WxPay.Configured() {
		wxClient, err = wxpay.New(ctx, wxpay.Config{
			AppID: cfg.WxPay.AppID, MchID: cfg.WxPay.MchID,
			MerchantSerialNo: cfg.WxPay.MerchantSerialNo,
			PrivateKeyPEM:    cfg.WxPay.PrivateKeyPEM,
			PublicKeyID:      cfg.WxPay.PublicKeyID,
			PublicKeyPEM:     cfg.WxPay.PublicKeyPEM,
			APIv3Key:         cfg.WxPay.APIv3Key,
			NotifyURL:        cfg.WxPay.NotifyURL,
		})
		if err != nil {
			return err
		}
	}
	pipelineRegistry := catalog.PipelineRegistry()
	onboardingsync.RegisterPipelines(pipelineRegistry)
	orch := pipeline.New(store.Pipelines(), enq, pipelineRegistry, pipeline.WithLogger(log))
	reg := job.NewRegistry()
	// Resolve each user's watch provider (COROS/Garmin) via the registry: MySQL
	// credential binding first, file-based config.json fallback (ADR 0010/0011).
	resolve := func(ctx context.Context, user string) (watchsync.Provider, error) {
		name, err := registry.Resolve(ctx, store, cfg.Runtime.DataDir, user)
		if err != nil {
			return nil, err
		}
		return registry.Build(name, store, watchRequestDelay)
	}
	// First-sync session reconcile (devops#1006, epic devops#1004 T02 + the
	// devops#1010 T06 stage chain): the onboarding-sync sweep closes the
	// session lifecycle's crash windows — pending dispatch rows older than
	// the grace window are re-enqueued (idempotency-key deduped), terminal
	// stage jobs are recorded onto their sessions, chunked backfill stages
	// are continued, the next stage of the chain is appended when its
	// predecessor completes, and waiting_legacy sessions resume after their
	// old full run finishes. Always on: no sessions → a no-op pass, and
	// turning the creation switch off must never strand in-flight sessions.
	onboardingSyncSvc, err := onboardingsync.New(onboardingsync.Config{
		Pipelines: orch,
		Store:     store, Enqueuer: enq, Jobs: store, Runs: store,
		JobType:             catalog.JobTypeOnboardingRecentSync,
		AnalysisJobType:     catalog.JobTypeOnboardingRecentAnalysis,
		HistoricalAuto:      cfg.Runtime.OnboardingHistoricalAuto && cfg.Runtime.HistoricalRecompute.Enabled && cfg.Runtime.HistoricalMetrics.Enabled,
		HistoricalPublisher: pub,
		HistoricalReplayAge: cfg.Retry.MaxBackoff + onboardingSweepInterval,
		LegacyFullPipeline:  catalog.PipelineOnboarding,
		Logger:              log,
	})
	if err != nil {
		return err
	}
	registerHandlers(reg, resolve, store, racedetection.New(raceClassifier), cfg.RaceDetection.MaxConcurrency, waClient, tsBlobStore, log, cfg.Runtime.WriteIsolation, onboardingSyncSvc, orch, cfg.Runtime.OnboardingHistoricalAuto, competitioncalendar.Config{
		Client:                waClient,
		Store:                 store,
		CompetitionGroupID:    cfg.WorldAthletics.CompetitionGroupID,
		CompetitionSubgroupID: cfg.WorldAthletics.CompetitionSubgroupID,
		DefaultYears:          cfg.WorldAthletics.Years,
		Logger:                log,
	}, chinaathcalendar.Config{
		Client:       caClient,
		Store:        store,
		DefaultYears: cfg.ChinaAth.Years,
		Logger:       log,
	}, wxClient, enq, cfg.Runtime.HistoricalRecompute, cfg.Runtime.HistoricalMetrics)
	policy := job.RetryPolicy{
		MaxAttempts: cfg.Retry.MaxAttempts,
		BaseBackoff: cfg.Retry.BaseBackoff,
		MaxBackoff:  cfg.Retry.MaxBackoff,
	}
	dispatcher := job.NewDispatcher(store.Jobs(), reg, pub, orch, policy, job.WithLogger(log), job.WithLease(cfg.Runtime.ClaimLease))

	// --- health ---
	hs := health.New(cfg.Runtime.HealthAddr, map[string]health.Check{
		"mysql": store.Ping,
		"rabbitmq": func(context.Context) error {
			if !conn.Healthy() {
				return errors.New("broker connection closed")
			}
			return nil
		},
	}, health.WithLogger(log))

	log.Info("worker starting",
		zap.String("version", appVersion()),
		zap.String("work_queue", cfg.Queues.Work),
		zap.Int("prefetch", cfg.Runtime.Prefetch),
		zap.Int("max_attempts", cfg.Retry.MaxAttempts),
		zap.String("health_addr", cfg.Runtime.HealthAddr),
		zap.String("ts_blob_bucket", cfg.TSBlob.Bucket),
		zap.Strings("registered_types", reg.Types()),
	)

	// --- run consumer + health server; first error or signal wins ---
	consumerErr := make(chan error, 1)
	healthErr := make(chan error, 1)
	go func() { consumerErr <- consumer.Run(ctx, dispatcher.Dispatch) }()
	go func() { healthErr <- hs.Run(ctx) }()

	// Reclaim jobs stranded by a dead worker: once at boot so a crashed
	// predecessor's in-flight work is picked up promptly, then on the cadence.
	// The lease CAS makes this safe to run on every replica.
	reclaim := func() {
		n, err := dispatcher.ReclaimStale(ctx, cfg.Runtime.ClaimLease)
		if err != nil {
			log.Warn("stale-running reclaim failed", zap.Error(err))
		} else if n > 0 {
			log.Info("reclaimed stale running jobs", zap.Int("count", n))
		}
	}
	go func() {
		reclaim()
		t := time.NewTicker(cfg.Runtime.ReclaimInterval)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				reclaim()
			}
		}
	}()

	// Periodic liveness heartbeat with running dispatch counters.
	started := time.Now()
	go func() {
		t := time.NewTicker(heartbeatInterval)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				s := dispatcher.Stats()
				log.Info("worker heartbeat",
					zap.Duration("uptime", time.Since(started).Round(time.Second)),
					zap.Int64("started", s.Started),
					zap.Int64("completed", s.Completed),
					zap.Int64("failed", s.Failed),
				)
			}
		}
	}()

	// The onboarding-sync service itself is wired before registerHandlers
	// (the watch_sync gap check and the stage executors all consume it); this
	// is only its sweep ticker.
	go func() {
		onboardingSyncSvc.Sweep(ctx) // boot pass: a crashed predecessor's backlog first
		t := time.NewTicker(onboardingSweepInterval)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				onboardingSyncSvc.Sweep(ctx)
			}
		}
	}()

	go func() {
		reconcile := func() {
			if err := orch.ReconcileManaged(ctx); err != nil {
				log.Warn("managed pipeline reconciliation failed", zap.Error(err))
			}
		}
		reconcile()
		t := time.NewTicker(2 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				reconcile()
			}
		}
	}()

	// Shipping-fee timeout sweeper (devops#904): runs the wxpay_order_close
	// sweep in-process on a fixed cadence (a nil client — module unconfigured
	// — skips it; pending_payment orders cannot exist in that deployment).
	// The sweep itself is idempotent, so a crash or overlap just redoes
	// zero-row work. Runs once at boot so a predecessor's backlog is serviced
	// immediately.
	if wxClient != nil {
		go func() {
			runWxpaySweep := func() {
				summary, err := wxpayclose.Sweep(ctx, store, wxClient, wxpayclose.DefaultAge, time.Now().UTC())
				if err != nil {
					log.Warn("wxpay order-close sweep failed", zap.Error(err))
					return
				}
				if summary.Expired > 0 {
					log.Info("wxpay order-close sweep",
						zap.Int("expired", summary.Expired),
						zap.Int("closed", summary.Closed),
						zap.Int("skipped", summary.Skipped))
				}
			}
			runWxpaySweep()
			t := time.NewTicker(wxpaySweepInterval)
			defer t.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-t.C:
					runWxpaySweep()
				}
			}
		}()
	}

	select {
	case <-ctx.Done():
		// SIGTERM: ctx is cancelled, so the in-flight handler unwinds. Wait for
		// the consumer to finish recording its requeue/terminal state before
		// closing the broker connection — otherwise the delivery is dropped and a
		// `running` job is stranded until the next lease reclaim.
		log.Info("shutdown signal received, draining")
		drainCtx, cancel := context.WithTimeout(context.Background(), cfg.Runtime.DrainTimeout)
		defer cancel()
		select {
		case err := <-consumerErr:
			if err != nil && !errors.Is(err, context.Canceled) {
				log.Warn("consumer exited during drain", zap.Error(err))
			}
			log.Info("drained in-flight work")
		case <-drainCtx.Done():
			log.Warn("drain timed out; in-flight jobs will be reclaimed by lease")
		}
		return nil
	case err := <-consumerErr:
		if err != nil && !errors.Is(err, context.Canceled) {
			return err
		}
		return nil
	case err := <-healthErr:
		if err != nil && !errors.Is(err, context.Canceled) {
			return err
		}
		return nil
	}
}

func newRaceClassifier(cfg config.RaceDetection) (racedetection.Classifier, error) {
	return racedetection.NewClassifier(racedetection.ProviderConfig{
		APIKind: cfg.APIKind, Endpoint: cfg.Endpoint, APIKey: cfg.APIKey,
		Model: cfg.Model, Timeout: cfg.Timeout,
	})
}

// newTSBlobStore builds the timeseries blob Store from the ts-blob config
// section (devops#784 Phase 0; shared by `stride worker` and `stride api`).
// cos.NewPrivateClient carries the fail-fast semantics: any empty field is an
// explicit boot error naming what is missing — this bucket is load-bearing,
// and since the thumbnail bucket stopped being the worker's degradable extra
// (devops#829) it is the only COS client the worker builds.
func newTSBlobStore(cfg config.TSBlob) (tsstore.Store, error) {
	cli, err := cos.NewPrivateClient(cos.Config{
		SecretID:  cfg.SecretID,
		SecretKey: cfg.SecretKey,
		Bucket:    cfg.Bucket,
		Region:    cfg.Region,
	})
	if err != nil {
		return nil, err
	}
	return tsstore.NewCOSStore(cli), nil
}

// registerHandlers wires job handlers. `hello` is the deploy smoke handler;
// `watch_sync` runs a user's watch-data sync (ADR 0011); `calibration` computes
// the athlete baseline and `compute` derives load/PMC/PBs from synced data,
// mode-aware (ADR 0020); `route_shapes` fills the route_thumb_json shape
// channel for the sync pipelines with the version-2 multi-stroke shape
// (devops#1037; the PNG-rendering route_thumbnails step is retired since
// devops#829 and kept one version as a logged no-op tombstone, and
// route_thumbnails_backfill is gone entirely), with
// `route_thumbnails_shape_backfill` as the operator-triggered, version-scoped
// and date-windowed historical recompute (devops#830/#1037);
// `race_calendar_sync` mirrors the World Athletics calendar (ccConfig),
// preceded by `fetch_wa_api_key` key discovery (waClient); `chinaath_race_calendar_sync`
// mirrors the 中国田协 catalogue (caConfig); `homecity_recompute` refreshes
// every user's resident-city snapshot; `ts_blob_gc` collects orphaned
// timeseries blobs (devops#785, operator-enqueued).
func registerHandlers(reg *job.Registry, resolve watchsync.Resolver, store *storage.Store, raceDetector *racedetection.Detector, raceConcurrency int, waClient *worldathletics.Client, tsBlobStore tsstore.Store, log *zap.Logger, isolation config.WriteIsolation, onboardingSyncSvc *onboardingsync.Service, orch *pipeline.Orchestrator, historicalAuto bool, ccConfig competitioncalendar.Config, caConfig chinaathcalendar.Config, wxClient *wxpay.Client, enq job.Enqueuer, histRecompute config.HistoricalRecompute, histMetrics config.HistoricalMetrics) {
	reg.MustRegister("hello", func(_ context.Context, j *job.Job, hb job.Heartbeat) (string, error) {
		_ = hb("greeting", 50)
		return fmt.Sprintf(`{"echo":%q}`, j.InputJSON), nil
	})
	// watch_sync: when write-isolation is enabled (devops#1005), each run
	// begins a per-user binding-revision + execution-lease session and
	// publishes through the fenced immutable-key path. Default off — the
	// flag may only be turned on once the old fixed-key writers are drained
	// (see config.WriteIsolation). The gap-check variant (devops#1010 AC3)
	// additionally re-checks an unfinished onboarding session's recent
	// activity window on every incremental run, so the cursor's
	// stop-at-first-existing rule cannot mask holes.
	var syncHandler job.Handler
	if isolation.Enabled {
		syncHandler = watchsync.NewIsolatedWithGapCheck(resolve, store, watchJobs, store, isolation.LeaseTTL, onboardingSyncSvc)
	} else {
		syncHandler = watchsync.New(resolve, store, watchJobs)
	}
	reg.MustRegister(watchsync.JobType, syncHandler)
	// onboarding_recent_sync (devops#1008 T04 + devops#1007 T03 + devops#1010
	// T06, epic devops#1004): the first-sync session's stage executor — the
	// recent stage (provider.RecentSyncer) and the chunked background
	// backfill + auxiliary stages (provider.BackfillSyncer). Always
	// registered — jobs are only dispatched for sessions created under the
	// api.features.onboarding-sync-session rollout switch, and a provider
	// without the range contracts fails the job PERMANENTLY instead of
	// poisoning the retry queue. Unlike watch_sync, the write-isolation
	// session is unconditional here: the onboarding path is new (no legacy
	// fixed-key writers to drain behind it), so every activity publish is
	// fenced from day one.
	recentResolve := func(ctx context.Context, user string) (onboardingrecent.Provider, error) {
		p, err := resolve(ctx, user)
		if err != nil {
			return nil, err
		}
		rs, ok := p.(provider.RecentSyncer)
		if !ok {
			return nil, onboardingrecent.ErrProviderNotRangeCapable
		}
		bs, _ := p.(provider.BackfillSyncer) // nil BackfillSyncer: backfill stages fail permanent provider_not_backfill_capable
		return recentRangeProvider{Provider: p, RecentSyncer: rs, BackfillSyncer: bs}, nil
	}
	recentHandler := onboardingrecent.New(onboardingrecent.Config{
		Resolve: recentResolve, Store: store, Sessions: store,
		Jobs: watchJobs, LeaseTTL: isolation.LeaseTTL,
		Aux: &onboardingrecent.AuxiliaryConfig{
			Race:   racehandler.New(store, raceDetector, raceConcurrency),
			Shapes: routethumbnails.NewShapes(store),
		},
	})
	reg.MustRegister(onboardingrecent.JobType, onboardingsync.ManagedStageHandler(store, orch, recentHandler, log))
	reg.MustRegister(racehandler.JobType, racehandler.New(store, raceDetector, raceConcurrency))
	reg.MustRegister(racehandler.BackfillJobType, racehandler.NewBackfill(store, raceDetector, raceConcurrency))
	calibrationHandler := compute.NewCalibration(store)
	computeHandler := compute.NewCompute(store)
	abilityHandler := compute.NewAbility(store)
	reg.MustRegister(compute.CalibrationJobType, calibrationHandler)
	reg.MustRegister(compute.ComputeJobType, computeHandler)
	reg.MustRegister(compute.AbilityJobType, abilityHandler)
	// onboarding_recent_analysis (devops#1009, epic devops#1004 T05): the
	// first-sync session's recent-analysis executor. It reuses the raw recent
	// executor for its cross-midnight top-up and the canonical
	// calibration/compute/ability handlers for the analysis itself — no second
	// algorithm, no second tables. Always registered, like the raw executor:
	// jobs only exist for sessions created under the rollout switch.
	reg.MustRegister(onboardinganalysis.JobType, onboardingsync.ManagedStageHandler(store, orch, onboardinganalysis.New(onboardinganalysis.Config{
		Store:       store,
		RawStage:    recentHandler,
		Calibration: calibrationHandler,
		Compute:     computeHandler,
		Ability:     abilityHandler,
	}), log))
	// #999 single-user evolved-v4 closed loop (publish/revoke/recompute):
	// registered so an authorized internal enqueue can dispatch it; nothing in
	// any pipeline or cron ever triggers it automatically.
	reg.MustRegister(compute.UserCalibrationJobType, compute.NewUserCalibration(store))
	// historical_calibration_recompute (devops#1011, epic devops#1004 T07):
	// the explicit historical-calibration recompute executor. Always
	// registered like the onboarding executors, but the rollout flag
	// (runtime.historical-recompute.enabled, DEFAULT OFF) keeps it inert — a
	// stray job on a flag-off worker fails permanently instead of running an
	// unauthorized production backfill. Dispatched via the internal jobs API or the onboarding sweep.
	runHistorical := historicalAuto && histRecompute.Enabled && histMetrics.Enabled
	validator := onboardingsync.HistoricalInputsValidator{
		Calibration: func(ctx context.Context, run *storage.HistoricalRecomputeRun) (string, error) {
			return historicalcalibration.CheckPinnedInputs(ctx, store, run)
		},
		Metrics: func(ctx context.Context, run *storage.HistoricalMetricsRun) (string, error) {
			return historicalmetrics.CheckPinnedInputs(ctx, store, run)
		},
	}
	reg.MustRegister(historicalcalibration.JobType, onboardingsync.ManagedHistoricalHandler(store, historicalcalibration.New(historicalcalibration.Config{
		Store:   store,
		Enabled: histRecompute.Enabled,
	}), runHistorical, validator))
	// historical_metrics_recompute (devops#1012, epic devops#1004 T08): the
	// explicit historical-metrics recompute executor (staged load/zones/PMC/
	// PB/L1 rebuild + one-transaction publication + as-of-day ability
	// refresh, consuming a frozen T07 calibration bundle). Always registered
	// like the calibration executor; the rollout flag
	// (runtime.historical-metrics-recompute.enabled, DEFAULT OFF) keeps it
	// inert — a stray job on a flag-off worker fails permanently instead of
	// running an unauthorized production rebuild. Dispatched via the internal
	// jobs API or the onboarding sweep.
	reg.MustRegister(historicalmetrics.JobType, onboardingsync.ManagedHistoricalHandler(store, historicalmetrics.New(historicalmetrics.Config{
		Store:   store,
		Enq:     enq,
		Enabled: histMetrics.Enabled,
	}), runHistorical, validator))
	// The sync pipelines' shape step (devops#829): fills route_thumb_json only —
	// it deliberately takes no COS client, nothing renders or uploads anymore.
	reg.MustRegister(routethumbnails.ShapesJobType, routethumbnails.NewShapes(store))
	// One-version tombstone for the retired PNG job: in-flight runs whose stored
	// definitions still carry the old step dispatch to this no-op instead of
	// terminally failing at dispatch.
	reg.MustRegister(routethumbnails.JobType, routethumbnails.NewDeprecated(log))
	// The historical shape fill (devops#830), operator-triggered per athlete.
	reg.MustRegister(routethumbnails.ShapeBackfillJobType, routethumbnails.NewShapeBackfill(store))
	// race_calendar_sync pipeline: discover the current WA API key (so a
	// rotation self-heals), then mirror the calendar with the discovered or the
	// configured key.
	reg.MustRegister(competitioncalendar.KeyJobType, competitioncalendar.NewKeyFetcher(waClient, competitioncalendar.DefaultSitePageURL, log))
	reg.MustRegister(competitioncalendar.JobType, competitioncalendar.New(ccConfig))
	// chinaath_race_calendar_sync pipeline: the single mirror step (the 田协
	// upstream needs no credentials, so there is no key-discovery step).
	reg.MustRegister(chinaathcalendar.JobType, chinaathcalendar.New(caConfig))
	// homecity_recompute pipeline: refresh every user's resident-city snapshot.
	reg.MustRegister(homecitysync.JobType, homecitysync.New(store))
	// ts_blob_gc: sweep orphaned timeseries blobs (devops#785). Enqueued by the
	// operator via the admin jobs API — the soak-window cadence is a human
	// decision, not a cron (production runs are the operator's call).
	reg.MustRegister(tsblob.GCJobType, tsblob.NewGCJobHandler(store, tsBlobStore))
	// wxpay_order_close (devops#904): close overdue pending_payment orders and
	// refund their points. The in-process ticker below drives it on a cadence;
	// the registration keeps it operator-triggerable via the internal jobs API.
	reg.MustRegister(wxpayclose.JobType, wxpayclose.New(store, wxClient, wxpayclose.DefaultAge))
}

// recentRangeProvider pairs the resolved watch provider with its onboarding
// range contracts (devops#1008 + devops#1010): the watch-sync resolver returns
// the provider slice watch_sync needs, and this adapter adds the
// SyncRecentRange half the recent-stage executor dispatches through plus the
// SyncBackfillRange half the chunked backfill stages dispatch through.
type recentRangeProvider struct {
	watchsync.Provider
	provider.RecentSyncer
	provider.BackfillSyncer
}
