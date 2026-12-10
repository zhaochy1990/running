// Subcommand `stride api`: the HTTP API server that fronts the async-job worker
// (ADR 0012). It lets internal callers and end users create Async Jobs and
// Pipeline Runs and poll their status. It shares internal/{job,storage,pipeline}
// with the worker but runs no consumer — it holds a MySQL connection and a
// RabbitMQ publisher only. Stays thin: load config, wire dependencies, serve
// until a shutdown signal. All logic lives in internal/.
package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/spf13/cobra"
	"github.com/zhaochy1990/x/logger"
	"go.uber.org/zap"

	"github.com/zhaochy1990/stride/internal/api"
	"github.com/zhaochy1990/stride/internal/authsvc"
	"github.com/zhaochy1990/stride/internal/catalog"
	"github.com/zhaochy1990/stride/internal/coachsvc"
	"github.com/zhaochy1990/stride/internal/config"
	"github.com/zhaochy1990/stride/internal/cos"
	"github.com/zhaochy1990/stride/internal/health"
	"github.com/zhaochy1990/stride/internal/job"
	"github.com/zhaochy1990/stride/internal/mq"
	"github.com/zhaochy1990/stride/internal/onboardingsync"
	"github.com/zhaochy1990/stride/internal/pipeline"
	"github.com/zhaochy1990/stride/internal/provider/amap"
	"github.com/zhaochy1990/stride/internal/storage"
	"github.com/zhaochy1990/stride/internal/tencentlbs"
	"github.com/zhaochy1990/stride/internal/userdata"
	"github.com/zhaochy1990/stride/internal/webhook"
	"github.com/zhaochy1990/stride/internal/wxpay"
)

func newAPICmd() *cobra.Command {
	return &cobra.Command{
		Use:   "api",
		Short: "Run the HTTP API server (jobs/pipelines + user profile/onboarding)",
		Args:  cobra.NoArgs,
		RunE: func(_ *cobra.Command, _ []string) error {
			return runAPI()
		},
	}
}

func runAPI() error {
	cfg := config.MustLoadAPI()

	log := logger.MustGetLogger(&cfg.Logger)
	defer func() { _ = log.Sync() }()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// --- MySQL (state) ---
	store, err := storage.Open(cfg.MySQL.DSN)
	if err != nil {
		return err
	}
	defer store.Close()
	if err := store.AutoMigrate(ctx); err != nil {
		return err
	}
	if err := store.AutoMigrateCoachSkills(ctx); err != nil {
		return err
	}
	// Watch-domain tables include provider credentials and activity metadata read
	// by the watch login/status surface.
	if err := store.AutoMigrateWatch(ctx); err != nil {
		return err
	}
	// user_profile + user_onboarding tables for the profile/onboarding surface
	// (ADR 0013). The worker does not need these.
	if err := store.AutoMigrateUsers(ctx); err != nil {
		return err
	}
	// First-sync session tables (devops#1006): the API creates/claims
	// sessions; the worker's reconcile sweep advances them.
	if err := store.AutoMigrateOnboardingSync(ctx); err != nil {
		return err
	}
	// Explicit historical-calibration recompute tables (devops#1011): the
	// worker is the only writer, but the API's account-erasure sweep must see
	// the schema (DeleteUserData guards on presence, migrating here keeps
	// production erasure strict rather than skipped).
	if err := store.AutoMigrateHistoricalRecompute(ctx); err != nil {
		return err
	}
	if err := store.AutoMigrateHistoricalMetrics(ctx); err != nil {
		return err
	}
	if err := store.AutoMigrateInjuries(ctx); err != nil {
		return err
	}
	// check_in_records + point_transactions + user_points back the daily
	// check-in / points-ledger surface (devops#883). Only the API writes them,
	// so the worker does not migrate these.
	if err := store.AutoMigrateCheckIn(ctx); err != nil {
		return err
	}
	if err := store.AutoMigratePoints(ctx); err != nil {
		return err
	}
	// user_addresses backs the address-book surface (devops#884). Only the API
	// touches it; the worker does not migrate it.
	if err := store.AutoMigrateAddresses(ctx); err != nil {
		return err
	}
	// user_body_composition_scan + user_body_composition_segment tables for
	// the body-composition read/write surface. User-entered (OCR/manual), not
	// watch-synced. The worker does not need these.
	if err := store.AutoMigrateBodyComposition(ctx); err != nil {
		return err
	}
	// race_goal table for the training-goal surface (ADR 0021). The worker does
	// not need this.
	if err := store.AutoMigrateGoals(ctx); err != nil {
		return err
	}
	// master_plan table for the master-plan read surface (ADR 0023). The worker
	// does not need this.
	if err := store.AutoMigrateMasterPlan(ctx); err != nil {
		return err
	}
	// legal_documents table for the compliance-declaration surface (admin
	// maintenance + the public read the app uses before login). The worker does
	// not need this.
	if err := store.AutoMigrateLegalDocuments(ctx); err != nil {
		return err
	}
	if err := store.AutoMigrateWeeklyPlan(ctx); err != nil {
		return err
	}
	// workout table for the unified workout surface (devops#586) — the worker
	// does not need this.
	if err := store.AutoMigrateWorkout(ctx); err != nil {
		return err
	}
	if err := store.AutoMigratePlanAdjustment(ctx); err != nil {
		return err
	}
	// plan_injury_state + plan_injury_checkin power the #858 PR-D injury mode
	// (self lifecycle + internal scan/worker channel).
	if err := store.AutoMigratePlanInjury(ctx); err != nil {
		return err
	}
	if err := store.AutoMigrateWeeklyFeedback(ctx); err != nil {
		return err
	}
	if err := store.AutoMigrateTeamLikes(ctx); err != nil {
		return err
	}
	// user_deletion_audit records every account-erasure attempt (admin or self).
	if err := store.AutoMigrateUserDeletionAudit(ctx); err != nil {
		return err
	}
	// user_home_city + user_home_city_history are written by the worker's
	// homecity recompute, but DeleteUserData (API-only) removes them during
	// account erasure; migrate here so erasure works on a database the worker
	// has not touched yet.
	if err := store.AutoMigrateHomeCity(ctx); err != nil {
		return err
	}
	// scheduled_workout rows back the watch workout-push API (device execution
	// state: pushed workouts + provider ids).
	if err := store.AutoMigrateScheduledWorkout(ctx); err != nil {
		return err
	}
	// race_calendar + race_calendar_item back the administrator race-calendar
	// surface. The worker owns the same schema for its sync pipelines; the API
	// migrates it too so its container can serve the admin tab independently.
	if err := store.AutoMigrateRaceCalendar(ctx); err != nil {
		return err
	}
	// race_favorite + race_plan back the user-facing race engagement surface
	// (issue #391). Only the API writes them, so the worker does not migrate
	// these.
	if err := store.AutoMigrateRaceFavorites(ctx); err != nil {
		return err
	}
	if err := store.AutoMigrateRacePlans(ctx); err != nil {
		return err
	}
	// user_custom_race backs the「我的比赛」custom-race surface (#474). Only the
	// API writes it, so the worker does not migrate it.
	if err := store.AutoMigrateUserCustomRaces(ctx); err != nil {
		return err
	}
	// roadmap_features + roadmap_votes back the product-roadmap surface
	// (devops#551). Only the API writes them, so the worker does not migrate.
	if err := store.AutoMigrateRoadmap(ctx); err != nil {
		return err
	}
	// feedbacks + feedback_replies back the user-feedback surface (devops#552).
	// Only the API writes them.
	if err := store.AutoMigrateFeedback(ctx); err != nil {
		return err
	}
	// race_strategy backs the coach race-strategy surface (#396). Only the API
	// writes it (coach + runner both go through endpoints), so the worker does
	// not migrate it.
	if err := store.AutoMigrateRaceStrategies(ctx); err != nil {
		return err
	}
	// race_content / race_content_item / race_city_content back the administrator
	// race-content surface (issue #318). Only the API writes content, so the
	// worker does not migrate these.
	if err := store.AutoMigrateRaceContent(ctx); err != nil {
		return err
	}
	// provider_events backs the watch-provider event-push receiver (devops#287).
	// Only the API writes it; the fetch handler's read migration lands with it.
	if err := store.AutoMigrateProviderEvents(ctx); err != nil {
		return err
	}

	// --- RabbitMQ (publisher only; no consumer) ---
	topo := mq.Topology{Work: cfg.Queues.Work, Retry: cfg.Queues.Retry, Poison: cfg.Queues.Poison}
	pub, err := mq.NewReconnectingPublisher(cfg.AMQP.URL, topo)
	if err != nil {
		return err
	}
	defer pub.Close()

	// --- wiring ---
	enq := job.NewStoreEnqueuer(store.Jobs(), pub)
	pipelineRegistry := catalog.PipelineRegistry()
	onboardingsync.RegisterPipelines(pipelineRegistry)
	orch := pipeline.New(store.Pipelines(), enq, pipelineRegistry, pipeline.WithLogger(log))

	// WeChat Pay module (devops#904): built only with a complete credential
	// set (public-key mode — the two keys must parse, fail fast rather than
	// half-serve). Unconfigured keeps the module inert: the pay endpoint and
	// the notify route stay unmounted and a fee-charged redemption answers
	// 503 payment_unavailable.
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

	verifier, err := api.NewJWTVerifier(cfg.API.Auth.PublicKeyPath, cfg.API.Auth.Issuer, cfg.API.Auth.Audience, cfg.API.Auth.AdminAudience)
	if err != nil {
		return err
	}
	authn := api.NewAuthenticator(cfg.API.InternalToken, verifier)

	// User/onboarding and team surfaces share one auth-service client.
	authClient := authsvc.New(cfg.API.AuthServiceURL, 5*time.Second)
	// Coach cleanup goes through the TypeScript coach service, forwarding the
	// caller's bearer (admin token or the user's own).
	coachClient := coachsvc.New(cfg.API.CoachServiceURL, 10*time.Second)

	// Feedback-image bucket (devops#552): the cos: block is now the API's own
	// (avatar + feedback images) — the worker stopped reading it when the
	// thumbnail PNG pipeline was retired (devops#829). An unconfigured bucket
	// keeps the API booting; the upload endpoint answers 503 cos_not_configured
	// (auth-service precedent).
	feedbackCos := cos.NewClient(cos.Config{
		SecretID:  cfg.COS.SecretID,
		SecretKey: cfg.COS.SecretKey,
		Bucket:    cfg.COS.Bucket,
		Region:    cfg.COS.Region,
		BaseURL:   cfg.COS.BaseURL,
	})
	// Timeseries blob bucket (devops#784): injected before the server can
	// serve, mirroring the worker, so the API's timeseries reads go
	// pointer-first with row fallback (devops#786 Phase 2 read switch).
	// Built at boot for the same fail-fast reason as in the worker — an
	// incomplete ts-blob section is an explicit error, never a silently
	// degraded read.
	tsBlobStore, err := newTSBlobStore(cfg.TSBlob)
	if err != nil {
		return err
	}
	store.SetTSBlobStore(tsBlobStore)
	providerLogin := providerLoginAdapter{store: store, delay: watchRequestDelay}
	providerInfo := providerInfoAdapter{store: store, delay: watchRequestDelay}
	// File-based provider-binding fallback (registry.ProviderName) reads
	// data/<uid>/config.json; MySQL is the primary binding, so a missing file
	// harmlessly resolves to the default provider.
	dataDir := os.Getenv("STRIDE_DATA_DIR")
	if dataDir == "" {
		dataDir = "data"
	}
	workoutPush := workoutPushAdapter{store: store, delay: watchRequestDelay, dataDir: dataDir}
	features := api.FeatureConfig{
		SyncDataAtOnboarding:      cfg.API.Features.SyncDataAtOnboarding,
		CoachAgentWeeklyPlanUsers: toUserSet(cfg.API.Features.CoachAgentWeeklyPlanUsers),
		CoachChatUsers:            toUserSet(cfg.API.Features.CoachChatUsers),
		CoachChatDebugUsers:       toUserSet(cfg.API.Features.CoachChatDebugUsers),
		CoachChatMaxMessageChars:  cfg.API.Features.CoachChatMaxMessageChars,
	}

	onboardingSyncSvc, err := onboardingsync.New(onboardingsync.Config{Pipelines: orch, Store: store, Logger: log})
	if err != nil {
		return err
	}
	if features.SyncDataAtOnboarding {
		providerLogin.onboarding = onboardingSyncSvc
	}

	skillGeneration := os.Getenv("COACH_SKILLS_GENERATION")
	svc := api.NewService(api.Config{
		CoachSkills: api.CoachSkillsConfig{
			Store:            store,
			Runtime:          coachsvc.NewSkillsClient(os.Getenv("COACH_SKILLS_RUNTIME_URL"), cfg.API.InternalToken),
			Generation:       skillGeneration,
			TrialEnvironment: os.Getenv("COACH_SKILLS_TRIAL_ENV"),
			TrialUsers:       toUserSet(strings.FieldsFunc(os.Getenv("COACH_SKILLS_TRIAL_USERS"), func(r rune) bool { return r == ',' || r == ' ' })),
		},
		Enqueuer:                enq,
		Jobs:                    store.Jobs(),
		JobsIdem:                store,
		JobsCreate:              store.InternalJobCreator(skillGeneration),
		JobsTransition:          store,
		JobsStale:               store,
		JobsAdminList:           store,
		Pipelines:               orch,
		Runs:                    store.Pipelines(),
		RunsList:                store,
		RunsAdminList:           store,
		RunsIdem:                store,
		JobUserInitiable:        catalog.JobUserInitiable(),
		PipelineUserInitiable:   catalog.PipelineUserInitiable(),
		WatchSyncJobType:        catalog.JobTypeWatchSync,
		SyncPipelineFull:        catalog.PipelineOnboarding,
		SyncPipelineIncremental: catalog.PipelineDataSync,
		JobCatalog:              apiJobCatalog(),
		PipelineCatalog:         apiPipelineCatalog(),
		UserStore:               store,
		InjuryStore:             store,
		CheckInStore:            store,
		RegistrationReceipts:    store,
		FriendInvitations:       store,
		OnboardingSyncService:   onboardingSyncSvc,
		PointsStore:             store,
		PointsAuth:              authClient,
		WxPayStore:              store,
		WxPay:                   wxClient,
		WxPayOpenID:             wxpayOpenIDResolver{client: authClient, token: cfg.API.InternalToken},
		AddressStore:            store,
		ProviderLogin:           providerLogin,
		ProviderInfo:            providerInfo,
		AuthNameSync:            authClient,
		AccountDeleter:          authClient,
		AdminAccountDeleter:     authClient,
		CoachDataDeleter:        coachClient,
		UserDataDirRemover:      userdata.NewRemover(dataDir),
		DeletionAuditStore:      store,
		Features:                features,
		ActivityStore:           store,
		ManualStrengthStore:     store,
		TeamAuth:                authClient,
		TeamStore:               store,
		GoalStore:               store,
		HealthStore:             store,
		StrideStore:             store,
		PBStore:                 store,
		RaceStore:               store,
		BodyCompositionStore:    store,
		AbilityStore:            store,
		PredictionStore:         store,
		AbilityBackfillJobType:  catalog.JobTypeAbility,
		MasterPlanStore:         store,
		WeeklyPlanStore:         store,
		PlanAdjustmentStore:     store,
		PlanInjuryStore:         store,
		LegalDocumentStore:      store,
		RaceCalendarStore:       store,
		RaceFavoriteStore:       store,
		PaceFavoriteStore:       store,
		RacePlanStore:           store,
		CustomRaceStore:         store,
		WorkoutStore:            store,
		RoadmapStore:            store,
		FeedbackStore:           store,
		FeedbackImages:          feedbackCos,
		RaceStrategyStore:       store,
		RaceContentStore:        store,
		RaceCatalogStore:        store,
		RaceItemGeocoder:        newAMapGeocoder(cfg.AMap),
		// Share-poster static-map proxy (devops#944): the client is passed
		// through unconfigured so the endpoint answers 503 and the poster
		// degrades the map layer until STRIDE_WORKER_TENCENT_LBS_API_KEY
		// lands (regression rides devops#949).
		PosterMap: tencentlbs.New(cfg.TencentLBS.APIKey, cfg.TencentLBS.Timeout),
		CityAIDraft: api.CityAIDraftConfig{
			Endpoint: cfg.CityAIDraft.Endpoint,
			APIKey:   cfg.CityAIDraft.APIKey,
			Model:    cfg.CityAIDraft.Model,
			Timeout:  cfg.CityAIDraft.Timeout,
		},
		WorkoutPusher:         workoutPush,
		ScheduledWorkoutStore: store,
		PushedScheduleReader:  store,
		// Watch-provider event-push ingress (devops#287). The coros adapter
		// registers only with a configured credential pair — an unconfigured
		// provider answers 404 rather than accepting unverified pushes. The
		// user resolver stays nil until the auth-service binding query ships;
		// nil resolves nothing, so events record without enqueuing.
		WebhookAdapters:       newWebhookAdapters(cfg),
		WebhookEventStore:     store,
		WebhookFetchJobType:   catalog.JobTypeProviderActivityFetch,
		WebhookEnqueueEnabled: cfg.Webhook.EnqueueEnabled,
		// Internal sync user list (devops#661) for the GHA workflows.
		SyncUserLister: store,
		// Weekly erasure-residue audit (devops#663).
		SyncUserAuditor: store,
		Auth:            authn,
		CORSOrigins:     cfg.API.CORSOrigins,
		SwaggerEnabled:  cfg.API.SwaggerEnabled,
		Health: map[string]health.Check{
			"mysql": store.Ping,
			"rabbitmq": func(context.Context) error {
				if !pub.Healthy() {
					return errors.New("broker connection closed")
				}
				return nil
			},
		},
		Logger: log,
	})

	gin.SetMode(gin.ReleaseMode)
	srv := &http.Server{Addr: cfg.API.Addr, Handler: svc.Router()}

	// Derive a browsable local URL from the listen address for the startup log.
	host, port, _ := net.SplitHostPort(cfg.API.Addr)
	if host == "" || host == "0.0.0.0" || host == "::" {
		host = "127.0.0.1"
	}
	baseURL := fmt.Sprintf("http://%s:%s", host, port)

	log.Info("api server listening",
		zap.String("version", appVersion()),
		zap.String("addr", cfg.API.Addr),
		zap.String("port", port),
		zap.String("url", baseURL),
		zap.Bool("swagger_enabled", cfg.API.SwaggerEnabled),
		zap.Strings("cors_origins", cfg.API.CORSOrigins),
	)
	if cfg.API.SwaggerEnabled {
		log.Info("swagger UI available", zap.String("url", baseURL+"/swagger/index.html"))
	}

	errCh := make(chan error, 1)
	go func() { errCh <- srv.ListenAndServe() }()

	select {
	case <-ctx.Done():
		log.Info("shutdown signal received, draining")
		shutCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		return srv.Shutdown(shutCtx)
	case err := <-errCh:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			return err
		}
		return nil
	}
}

// apiJobCatalog maps the shared job catalog into the API's discovery DTOs for
// GET /jobs (input schema + example per type).
func apiJobCatalog() []api.JobCatalogEntry {
	specs := catalog.Jobs()
	out := make([]api.JobCatalogEntry, len(specs))
	for i, s := range specs {
		out[i] = api.JobCatalogEntry{
			Type:          s.Type,
			Description:   s.Description,
			UserInitiable: s.UserInitiable,
			InputSchema:   s.InputSchema,
			ExampleInput:  s.ExampleInput,
		}
	}
	return out
}

// apiPipelineCatalog maps the shared pipeline catalog into the API's discovery
// DTOs for GET /pipelines (steps + input schema + example per pipeline).
func apiPipelineCatalog() []api.PipelineCatalogEntry {
	specs := catalog.Pipelines()
	out := make([]api.PipelineCatalogEntry, len(specs))
	for i, s := range specs {
		steps := make([]api.PipelineStepInfo, len(s.Def.Steps))
		for j, st := range s.Def.Steps {
			steps[j] = api.PipelineStepInfo{Name: st.Name, JobType: st.JobType, ContinueOnFailure: st.ContinueOnFailure}
		}
		out[i] = api.PipelineCatalogEntry{
			Name:          s.Def.Name,
			Description:   s.Description,
			UserInitiable: s.UserInitiable,
			Steps:         steps,
			InputSchema:   s.InputSchema,
			ExampleInput:  s.ExampleInput,
		}
	}
	return out
}

// newWebhookAdapters builds the provider adapter registry from config: a
// provider registers only when its credentials are fully configured.
func newWebhookAdapters(cfg *config.APIConfig) map[string]webhook.Adapter {
	adapters := map[string]webhook.Adapter{}
	if cfg.Webhook.CorosClient != "" && cfg.Webhook.CorosSecret != "" {
		a := webhook.NewCorosAdapter(cfg.Webhook.CorosClient, cfg.Webhook.CorosSecret)
		adapters[a.Provider()] = a
	}
	return adapters
}

// newAMapGeocoder adapts the optional Amap client to the api geocoder
// interface. An empty key returns nil, which disables geocoding.
func newAMapGeocoder(cfg config.AMap) api.RaceItemGeocoder {
	client := amap.New(cfg.APIKey, cfg.Timeout)
	if !client.IsConfigured() {
		return nil
	}
	return amapGeocoder{client: client}
}

type amapGeocoder struct{ client *amap.Client }

func (g amapGeocoder) Geocode(ctx context.Context, address, city string) (float64, float64, bool) {
	result, err := g.client.Geocode(ctx, address, city)
	if err != nil || result == nil {
		return 0, 0, false
	}
	return result.Latitude, result.Longitude, true
}
