// Package config loads the worker's configuration with github.com/zhaochy1990/x
// viper loader: a YAML file supplies non-secret defaults, and STRIDE_WORKER_*
// environment variables override any key (secrets like the MySQL DSN and AMQP
// URL are supplied only via env). Validation uses validator/v10 struct tags.
// See docs/adr/0002.
package config

import (
	"os"
	"time"

	"github.com/zhaochy1990/x/logger"
	xviper "github.com/zhaochy1990/x/viper"
)

// EnvPrefix is prepended (with an underscore) to every override env var, and
// "-"/"." in a key become "_". So queues.work -> STRIDE_WORKER_QUEUES_WORK,
// retry.max-attempts -> STRIDE_WORKER_RETRY_MAX_ATTEMPTS, mysql.dsn ->
// STRIDE_WORKER_MYSQL_DSN.
const EnvPrefix = "STRIDE_WORKER"

// DefaultConfigFile is used when neither an explicit path nor CONFIG_PATH is set.
const DefaultConfigFile = "config.yml"

// Config is the fully-resolved worker configuration.
type Config struct {
	Logger         logger.LoggerConfig `mapstructure:"logger"`
	MySQL          MySQL               `mapstructure:"mysql"`
	AMQP           AMQP                `mapstructure:"amqp"`
	Queues         Queues              `mapstructure:"queues"`
	Retry          Retry               `mapstructure:"retry"`
	Runtime        Runtime             `mapstructure:"runtime"`
	RaceDetection  RaceDetection       `mapstructure:"race-detection"`
	COS            COS                 `mapstructure:"cos"`
	TSBlob         TSBlob              `mapstructure:"ts-blob"`
	WorldAthletics WorldAthletics      `mapstructure:"world-athletics"`
	ChinaAth       ChinaAth            `mapstructure:"china-ath"`
	WxPay          WxPay               `mapstructure:"wxpay"`
}

// MySQL holds the datastore connection (secret; env-only).
type MySQL struct {
	DSN string `mapstructure:"dsn" validate:"required"`
}

// AMQP holds the broker connection (secret; env-only).
type AMQP struct {
	URL string `mapstructure:"url" validate:"required"`
}

// Queues names the three RabbitMQ queues.
type Queues struct {
	Work   string `mapstructure:"work" validate:"required"`
	Retry  string `mapstructure:"retry" validate:"required"`
	Poison string `mapstructure:"poison" validate:"required"`
}

// Retry is the bounded-retry + backoff policy.
type Retry struct {
	MaxAttempts int           `mapstructure:"max-attempts" validate:"min=1"`
	BaseBackoff time.Duration `mapstructure:"base-backoff" validate:"required"`
	MaxBackoff  time.Duration `mapstructure:"max-backoff" validate:"required"`
}

// Runtime holds process-level knobs.
type Runtime struct {
	Prefetch   int    `mapstructure:"prefetch" validate:"min=1"`
	HealthAddr string `mapstructure:"health-addr" validate:"required"`
	// DataDir is the athlete data root used only for the file-based provider-
	// binding fallback (registry.ProviderName). Empty is fine — the MySQL
	// binding is primary and an absent file resolves to the default provider.
	DataDir string `mapstructure:"data-dir"`
	// ClaimLease is how long a running job's lease may go unrenewed before
	// another worker may reclaim it (requeue, or fail once the attempt budget is
	// spent). It must comfortably exceed the renewal tick (lease/3).
	ClaimLease time.Duration `mapstructure:"claim-lease" validate:"required"`
	// ReclaimInterval is how often a worker sweeps for expired-lease jobs.
	ReclaimInterval time.Duration `mapstructure:"reclaim-interval" validate:"required"`
	// DrainTimeout bounds how long shutdown waits for the in-flight job to
	// unwind before exiting; the lease reclaim covers anything still running.
	DrainTimeout time.Duration `mapstructure:"drain-timeout" validate:"required"`
	// WriteIsolation gates the activity write-isolation path (devops#1005):
	// per-user binding revision + execution lease + immutable revision+hash
	// curve keys, validated inside the storage publish transaction. DEFAULT
	// OFF. Enabling is a rollout decision with a hard precondition: every
	// worker still writing the old fixed ts/v1 keys must be drained first —
	// a mixed fleet lets an unfenced writer overwrite fenced pointers (the
	// new onboarding entry points stay closed until then, per the epic's
	// rollout order).
	WriteIsolation WriteIsolation `mapstructure:"write-isolation"`
	// HistoricalRecompute gates the explicit historical-calibration recompute
	// capability (devops#1011, epic devops#1004 T07): the auditable,
	// single-worker baseline run over the 365-day target window.
	// DEFAULT OFF. The spec authorizes developing the capability, not running
	// production backfills — a stray job reaching a worker with the flag off
	// fails permanently (historical_recompute_disabled) instead of executing.
	HistoricalRecompute HistoricalRecompute `mapstructure:"historical-recompute"`
	// HistoricalMetrics gates the explicit historical-metrics recompute
	// capability (devops#1012, epic devops#1004 T08): the staged,
	// chunk-resumable rebuild of historical derived metrics (load/zones/PMC/
	// PB/L1 + the as-of-day ability refresh) consuming a frozen T07
	// calibration bundle. DEFAULT OFF; a stray job on a flag-off worker fails
	// permanently (historical_metrics_disabled) instead of executing.
	HistoricalMetrics HistoricalMetrics `mapstructure:"historical-metrics-recompute"`
	// OnboardingHistoricalAuto gates automatic dispatch separately from manual execution.
	OnboardingHistoricalAuto bool `mapstructure:"onboarding-historical-auto"`
}

// HistoricalMetrics configures the explicit historical-metrics recompute
// executor (devops#1012). Default off.
type HistoricalMetrics struct {
	// Enabled turns the executor on. Default false.
	Enabled bool `mapstructure:"enabled"`
}

// HistoricalRecompute configures the explicit historical-calibration recompute
// executor (devops#1011). Default off.
type HistoricalRecompute struct {
	// Enabled turns the executor on. Default false.
	Enabled bool `mapstructure:"enabled"`
}

// WriteIsolation configures the activity write-isolation path (devops#1005).
type WriteIsolation struct {
	// Enabled turns the isolated publish path on. Default false.
	Enabled bool `mapstructure:"enabled"`
	// LeaseTTL is how long an unrenewed per-user execution lease stays valid
	// before another worker may take it over (the fencing token increments,
	// fencing the old holder out of its next publish). Zero means
	// storage.DefaultWatchExecLeaseTTL. Must comfortably exceed the worker's
	// renewal cadence (TTL/3).
	LeaseTTL time.Duration `mapstructure:"lease-ttl" validate:"omitempty,gt=0"`
}

// RaceDetection configures the independent activity classifier. The API key is
// required at worker boot and should be supplied through
// STRIDE_WORKER_RACE_DETECTION_API_KEY.
type RaceDetection struct {
	APIKind        string        `mapstructure:"api-kind" validate:"required,oneof=chat-completions responses"`
	Endpoint       string        `mapstructure:"endpoint" validate:"required,url"`
	APIKey         string        `mapstructure:"api-key" validate:"required"`
	Model          string        `mapstructure:"model" validate:"required"`
	Timeout        time.Duration `mapstructure:"timeout" validate:"gt=0"`
	MaxConcurrency int           `mapstructure:"max-concurrency" validate:"min=1"`
}

// COS is the Tencent Cloud bucket holding route-thumbnail PNGs, supplied
// through STRIDE_WORKER_COS_*. Every field is optional: with any of them empty
// the thumbnail job skips itself rather than failing, because thumbnails are
// cosmetic and must never block a sync.
type COS struct {
	SecretID  string `mapstructure:"secret-id"`
	SecretKey string `mapstructure:"secret-key"`
	Bucket    string `mapstructure:"bucket"`
	Region    string `mapstructure:"region"`
	// BaseURL is the public origin prepended to the object key when building
	// the URL stored on the activity row.
	BaseURL string `mapstructure:"base-url"`
}

// TSBlob configures the PRIVATE Tencent COS bucket holding per-activity
// timeseries blobs (devops#784, timeseries→COS migration Phase 0) — a separate
// bucket from the thumbnails above, with no public origin. Per devops#779 the
// credentials are the SAME TENCENT_COS_* pair (zero new sub-account): k8s maps
// STRIDE_WORKER_TS_BLOB_SECRET_ID/_SECRET_KEY from the existing stride-secrets
// keys; local/testing stacks point at the production bucket read-only (that
// read-only-ness is a discipline guarantee, devops#778 decision 2 — the key
// itself can write). Unlike COS, this section is load-bearing, not decorative:
// boot fails with an explicit error when a field is empty — no inert client,
// no silent skip.
type TSBlob struct {
	SecretID  string `mapstructure:"secret-id"`
	SecretKey string `mapstructure:"secret-key"`
	Bucket    string `mapstructure:"bucket"`
	Region    string `mapstructure:"region"`
}

// WorldAthletics configures the World Athletics GraphQL client used by the
// race_calendar_sync pipeline. The API key is NOT a secret — World
// Athletics embeds it in the site's JS bundle, so it ships as a config.yml
// default and can be rotated via STRIDE_WORKER_WORLD_ATHLETICS_API_KEY if
// upstream changes it. CompetitionGroupID pins which calendar is mirrored
// (3775 = World Athletics Label Road Races); an empty Years means "the current
// Shanghai year". Every field is optional (like COS): the worker boots without
// the section, and a job run then fails loudly if the endpoint was never
// configured.
type WorldAthletics struct {
	Endpoint              string        `mapstructure:"endpoint"`
	APIKey                string        `mapstructure:"api-key"`
	CompetitionGroupID    int           `mapstructure:"competition-group-id"`
	CompetitionSubgroupID int           `mapstructure:"competition-subgroup-id"`
	Years                 []string      `mapstructure:"years"`
	Timeout               time.Duration `mapstructure:"timeout"`
}

// ChinaAth configures the 中国田协 competition-list client used by the
// chinaath_race_calendar_sync pipeline. The upstream needs no credentials, so
// every field is optional: the worker boots without the section, and a job run
// then fails loudly if the endpoint was never configured. An empty Years means
// "the current and next Shanghai years" (the handler's default; the catalogue
// also carries years of history, which a plain mirror must not touch).
type ChinaAth struct {
	Endpoint string        `mapstructure:"endpoint"`
	Years    []string      `mapstructure:"years"`
	Timeout  time.Duration `mapstructure:"timeout"`
}

// WxPay configures the WeChat Pay APIv3 module (devops#904, shipping-fee
// checkout). Every field is optional: with any of them empty the module is
// inert — fee-charged redemptions answer 503 payment_unavailable, the notify
// route and the pay endpoint stay unmounted, and the worker skips the timeout
// sweep. The merchant runs WeChat Pay's public-key mode: callbacks verify
// against the platform public key, not a downloaded platform certificate.
// Secrets ride the stride-secrets keys WXPAY_APPID / WXPAY_MCHID /
// WXPAY_MERCHANT_SERIAL_NO / WXPAY_PRIVATE_KEY_PEM / WXPAY_PUBLIC_KEY_ID /
// WXPAY_PUBLIC_KEY_PEM / WXPAY_APIV3_KEY (see k8s/scripts/create-secrets.sh),
// injected as the STRIDE_WORKER_WXPAY_* env vars below; notify-url is
// deployment config, not a secret.
type WxPay struct {
	// AppID is the miniprogram's appid (JSAPI payer context).
	AppID string `mapstructure:"app-id"`
	// MchID is the WeChat Pay merchant id.
	MchID string `mapstructure:"mch-id"`
	// MerchantSerialNo is the merchant API certificate serial number.
	MerchantSerialNo string `mapstructure:"merchant-serial-no"`
	// PrivateKeyPEM is the merchant API certificate private key, full PEM
	// text (secret; newlines survive k8s secret env injection).
	PrivateKeyPEM string `mapstructure:"private-key-pem"`
	// PublicKeyID is the WeChat Pay public key id (PUB_KEY_ID_...), the value
	// the callback Wechatpay-Serial header carries (secret).
	PublicKeyID string `mapstructure:"public-key-id"`
	// PublicKeyPEM is the WeChat Pay platform public key, full PEM text
	// (secret; public-key mode credential — see WxPay doc above).
	PublicKeyPEM string `mapstructure:"public-key-pem"`
	// APIv3Key decrypts callback payloads (secret).
	APIv3Key string `mapstructure:"apiv3-key"`
	// NotifyURL is the absolute https callback endpoint the prepay requests
	// name; no query string.
	NotifyURL string `mapstructure:"notify-url"`
}

// Configured reports whether the credentials are complete enough to run the
// module; anything less keeps it inert rather than half-working.
func (w WxPay) Configured() bool {
	return w.AppID != "" && w.MchID != "" && w.MerchantSerialNo != "" &&
		w.PrivateKeyPEM != "" && w.PublicKeyID != "" && w.PublicKeyPEM != "" &&
		w.APIv3Key != "" && w.NotifyURL != ""
}

// MustLoad resolves the config path (explicit CONFIG_PATH env, else
// DefaultConfigFile) and loads it, panicking on any error (fail-fast at boot).
func MustLoad() *Config {
	path := os.Getenv("CONFIG_PATH")
	if path == "" {
		path = DefaultConfigFile
	}
	return MustLoadFrom(path)
}

// MustLoadFrom loads configuration from an explicit YAML path (used by tests).
func MustLoadFrom(path string) *Config {
	var cfg Config
	xviper.MustLoadConfig(EnvPrefix, path, &cfg)
	return &cfg
}

// RaceDetectionRuntimeConfig contains the independent detector's complete
// runtime dependencies without unrelated worker queues or AMQP configuration.
type RaceDetectionRuntimeConfig struct {
	MySQL         MySQL         `mapstructure:"mysql"`
	RaceDetection RaceDetection `mapstructure:"race-detection"`
}

// MustLoadRaceDetectionRuntimeFrom loads MySQL and race-detection settings from
// one config file with the same STRIDE_WORKER_* overrides as the worker.
func MustLoadRaceDetectionRuntimeFrom(path string) *RaceDetectionRuntimeConfig {
	var cfg RaceDetectionRuntimeConfig
	xviper.MustLoadConfig(EnvPrefix, path, &cfg)
	return &cfg
}

// TSBlobRuntimeConfig is the tsblob CLI's (backfill/audit) view of the shared
// config.yml: the MySQL handle plus the timeseries bucket section. Loading
// only these two sections keeps the CLI from demanding AMQP/queue/race-detection
// required fields it never uses, while the same STRIDE_WORKER_* env namespace
// and config file keep it in lockstep with the worker deployment it runs
// against (devops#785).
type TSBlobRuntimeConfig struct {
	MySQL  MySQL  `mapstructure:"mysql"`
	TSBlob TSBlob `mapstructure:"ts-blob"`
}

// MustLoadTSBlobRuntimeFrom loads MySQL and ts-blob settings from one config
// file with the same STRIDE_WORKER_* overrides as the worker.
func MustLoadTSBlobRuntimeFrom(path string) *TSBlobRuntimeConfig {
	var cfg TSBlobRuntimeConfig
	xviper.MustLoadConfig(EnvPrefix, path, &cfg)
	return &cfg
}

// --- cmd/api configuration ---------------------------------------------------
//
// The HTTP API is a separate binary (ADR 0012) with its own required fields, so
// it loads its own struct rather than reusing Config (whose required MySQL/AMQP/
// queue/retry/runtime fields the worker validates). Both binaries read the same
// config.yml and the same STRIDE_WORKER_* env namespace; the worker ignores the
// api: section and the API ignores retry:/runtime:.

// APIConfig is the fully-resolved configuration for the HTTP API server.
type APIConfig struct {
	Logger      logger.LoggerConfig `mapstructure:"logger"`
	MySQL       MySQL               `mapstructure:"mysql"`
	AMQP        AMQP                `mapstructure:"amqp"`
	Queues      Queues              `mapstructure:"queues"`
	API         API                 `mapstructure:"api"`
	CityAIDraft CityAIDraft         `mapstructure:"city-ai-draft"`
	AMap        AMap                `mapstructure:"amap"`
	TencentLBS  TencentLBS          `mapstructure:"tencent-lbs"`
	Webhook     Webhook             `mapstructure:"webhook"`
	// WxPay is the WeChat Pay module (devops#904); same section the worker
	// uses for the timeout-close sweep. Unconfigured = module inert.
	WxPay WxPay `mapstructure:"wxpay"`
	// COS is the Tencent bucket the API process needs for the feedback-image
	// upload endpoint (devops#552); same section the worker uses for route
	// thumbnails. Leave any field empty and the upload endpoint answers 503.
	COS COS `mapstructure:"cos"`
	// TSBlob is the private timeseries bucket (devops#784); same section the
	// worker uses. Unlike COS, an incomplete section fails boot (see TSBlob).
	TSBlob TSBlob `mapstructure:"ts-blob"`
}

// API holds the HTTP API server knobs.
type API struct {
	// Addr is the listen address, e.g. ":8080".
	Addr string `mapstructure:"addr" validate:"required"`
	// CORSOrigins is the allow-list of browser origins (direct-browser tier).
	CORSOrigins []string `mapstructure:"cors-origins"`
	// InternalToken authenticates the server-to-server tier (X-Internal-Token).
	// Secret; supply via STRIDE_WORKER_API_INTERNAL_TOKEN, never commit.
	InternalToken string `mapstructure:"internal-token" validate:"required"`
	// SwaggerEnabled gates the /swagger UI + spec (off in prod, ADR 0012).
	SwaggerEnabled bool    `mapstructure:"swagger-enabled"`
	Auth           APIAuth `mapstructure:"auth"`
	// AuthServiceURL is the in-house auth-service origin used to mirror a user's
	// display name (ADR 0013). Empty disables the best-effort write-back.
	AuthServiceURL string `mapstructure:"auth-service-url"`
	// CoachServiceURL is the TypeScript coach-service origin. The API drives its
	// account-erasure endpoint when deleting a user (admin and self-delete).
	// Empty disables coach cleanup, which is only acceptable in environments
	// without the coach service.
	CoachServiceURL string `mapstructure:"coach-service-url"`
	// Features are the config-driven flags echoed in GET /api/users/me/profile,
	// mirroring the Python server config (ADR 0013).
	Features APIFeatures `mapstructure:"features"`
}

// APIFeatures are the onboarding/coach feature flags returned in the profile
// response. sync-data-at-onboarding is a global bool; the coach-*-users lists
// are per-user allow-lists (membership = flag true). Mirrors the Python
// stride_server config; kept in sync manually during coexistence (ADR 0013).
type APIFeatures struct {
	OnboardingManagedPipelineUsers []string `mapstructure:"onboarding-managed-pipeline-users"`
	OnboardingManagedPipelines     bool     `mapstructure:"onboarding-managed-pipelines"`
	SyncDataAtOnboarding           bool     `mapstructure:"sync-data-at-onboarding"`
	// OnboardingSyncSession is the NEW first-sync session rollout switch
	// (devops#1006, epic devops#1004): it gates the POST/GET
	// /api/users/me/onboarding/sync entry points TOGETHER with the
	// sync-data-at-onboarding master switch (both must be on; turning the
	// master off keeps the original disable semantics). DEFAULT OFF. Rollout
	// preconditions: the write-isolation fleet gate (devops#1005) enabled
	// with old fixed-key writers drained, and workers carrying the
	// onboarding_recent_sync executor deployed. The COROS executor shipped
	// with T04 (devops#1008) and the Garmin executor with T03 (devops#1007);
	// T06 (devops#1010) added the chunked background backfill stages
	// (extended_raw / historical_raw / auxiliary) behind the SAME switch —
	// sessions created under it get the full stage chain, sessions created
	// before it are advanced by the always-on sweep, and turning the switch
	// back off stops new sessions while existing ones finish or safely hang.
	// Both bound providers are range-capable, so opening the switch is an
	// operator cohort decision (a provider without the range contracts
	// still fails its stage job permanently as provider_not_capable).
	OnboardingSyncSession     bool     `mapstructure:"onboarding-sync-session"`
	CoachAgentWeeklyPlanUsers []string `mapstructure:"coach-agent-weekly-plan-users"`
	CoachChatUsers            []string `mapstructure:"coach-chat-users"`
	CoachChatDebugUsers       []string `mapstructure:"coach-chat-debug-users"`
	CoachChatMaxMessageChars  int      `mapstructure:"coach-chat-max-message-chars"`
}

// CityAIDraft configures the OpenAI-compatible chat-completions client behind
// the city-content AI draft endpoint (issue #332). Every field is optional: an
// empty API key keeps the endpoint answering 501 ai_draft_not_configured so the
// capability can be rolled out gradually without breaking the admin dashboard.
// The API key is a secret and must be supplied via
// STRIDE_WORKER_CITY_AI_DRAFT_API_KEY.
type CityAIDraft struct {
	Endpoint string        `mapstructure:"endpoint"`
	APIKey   string        `mapstructure:"api-key"`
	Model    string        `mapstructure:"model"`
	Timeout  time.Duration `mapstructure:"timeout"`
}

// AMap configures the Amap (高德) geocoding client that resolves race-calendar
// venue names to WGS84 coordinates for the deterministic race matcher. Every
// field is optional: an empty API key disables geocoding (venue names are
// stored without coordinates, as before) so the rollout needs no coordinated
// config change. The API key is a secret and must be supplied via
// STRIDE_WORKER_AMAP_API_KEY.
type AMap struct {
	APIKey  string        `mapstructure:"api-key"`
	Timeout time.Duration `mapstructure:"timeout"`
}

// TencentLBS configures the Tencent LBS static-map client behind the share
// poster's map layer (devops#943 spike plan B, devops#944). Every field is
// optional: an empty API key keeps the proxy endpoint mounted but answering
// 503 map_proxy_not_configured, and the miniprogram degrades the map layer
// to a placeholder — the key cannot ship in the miniprogram bundle, so the
// API is its only egress. The key is a secret supplied via
// STRIDE_WORKER_TENCENT_LBS_API_KEY.
type TencentLBS struct {
	APIKey  string        `mapstructure:"api-key"`
	Timeout time.Duration `mapstructure:"timeout"`
}

// Webhook configures the watch-provider event-push receiver (devops#287,
// POST /webhook/push/{provider}). The COROS client/secret pair is issued by
// the COROS open platform; both are secrets supplied via
// STRIDE_WORKER_WEBHOOK_COROS_CLIENT / _SECRET (never committed), and an
// empty pair leaves the coros adapter unregistered (its pushes answer 404).
// See config.yml's webhook section for why enqueue-enabled must stay false
// until the provider_activity_fetch handler ships.
type Webhook struct {
	EnqueueEnabled bool   `mapstructure:"enqueue-enabled"`
	CorosClient    string `mapstructure:"coros-client"`
	CorosSecret    string `mapstructure:"coros-secret"`
}

// APIAuth configures RS256 verification of end-user JWTs (direct-browser tier).
// Issuer/audience/public key MUST match the in-house auth-service that the Azure
// stack uses, since the browser presents that same token (ADR 0012).
type APIAuth struct {
	Issuer        string `mapstructure:"issuer" validate:"required"`
	Audience      string `mapstructure:"audience" validate:"required"`
	AdminAudience string `mapstructure:"admin-audience"`
	PublicKeyPath string `mapstructure:"public-key-path" validate:"required"`
}

// MustLoadAPI loads the API configuration, panicking on any error (fail-fast).
func MustLoadAPI() *APIConfig {
	path := os.Getenv("CONFIG_PATH")
	if path == "" {
		path = DefaultConfigFile
	}
	return MustLoadAPIFrom(path)
}

// MustLoadAPIFrom loads API configuration from an explicit YAML path (tests).
func MustLoadAPIFrom(path string) *APIConfig {
	var cfg APIConfig
	xviper.MustLoadConfig(EnvPrefix, path, &cfg)
	return &cfg
}

// --- cmd/plan-eval configuration ----------------------------------------------
//
// The plan-evaluation API (devops#1055) is an internal administrator service in
// the same binary: it freezes inputs, starts per-version eval workers and
// evaluates artifacts. It owns a dedicated MySQL database and never touches the
// production user database, so it loads its own struct with its own section.

// PlanEvalConfig is the fully-resolved configuration for `stride plan-eval`.
type PlanEvalConfig struct {
	Logger   logger.LoggerConfig `mapstructure:"logger"`
	PlanEval PlanEval            `mapstructure:"plan-eval"`
}

// PlanEval holds the plan-evaluation API knobs. Every secret (DSN, AMQP URL,
// worker token, secret key) is supplied via STRIDE_WORKER_PLAN_EVAL_* and is
// never committed.
type PlanEval struct {
	// Addr is the listen address, e.g. ":8080".
	Addr string `mapstructure:"addr" validate:"required"`
	// MySQLDSN points at the dedicated plan-eval database (separate from `stride`).
	MySQLDSN string `mapstructure:"mysql-dsn" validate:"required"`
	// AMQPURL is the broker the eval queues live on (same broker as production,
	// separate per-version queues).
	AMQPURL string `mapstructure:"amqp-url" validate:"required"`
	// RabbitManagementURL is the broker's management API origin, used to read
	// ready/unacknowledged counts before a worker Deployment may be deleted. It
	// authenticates with the user embedded in amqp-url.
	RabbitManagementURL string `mapstructure:"rabbit-management-url" validate:"required"`
	// WorkerToken authenticates eval workers on the internal routes
	// (X-Plan-Eval-Token). A separate identity from admins and from the Go API's
	// X-Internal-Token.
	WorkerToken string `mapstructure:"worker-token" validate:"required"`
	// SecretKey encrypts launch environment values (model API keys) at rest:
	// 32 random bytes, base64.
	SecretKey string `mapstructure:"secret-key" validate:"required"`
	// WorkerImageRepository is the stride-coach-worker image repository; an agent
	// version is one of its tags.
	WorkerImageRepository string `mapstructure:"worker-image-repository" validate:"required"`
	// MinimumAgentVersion is an exclusive CalVer threshold for new tasks.
	MinimumAgentVersion  string `mapstructure:"minimum-agent-version" validate:"required"`
	RequiredEnvContracts string `mapstructure:"required-env-contracts" validate:"required"`
	// Deployer selects how eval workers are started: "kubernetes" (in-cluster
	// Deployments per agent version) or "none" (messages are published, workers
	// are started by hand — local runs without a cluster).
	Deployer string `mapstructure:"deployer" validate:"required"`
	// WorkerAPIURL is how eval workers reach this service; WorkerAMQPURL is the
	// broker URL handed to them. Both are injected into the worker Deployment.
	WorkerAPIURL  string `mapstructure:"worker-api-url"`
	WorkerAMQPURL string `mapstructure:"worker-amqp-url"`
	// WorkerPullSecret names the imagePullSecrets entry for eval workers
	// ("" pulls anonymously).
	WorkerPullSecret string `mapstructure:"worker-pull-secret"`
	// KubernetesNamespace overrides the namespace the eval worker Deployments
	// live in. Empty = the namespace of this pod's ServiceAccount.
	KubernetesNamespace string `mapstructure:"kubernetes-namespace"`
	// PresetSnapshotPath is a private runner snapshot JSON or gzip file.
	PresetSnapshotPath string `mapstructure:"preset-snapshot-path"`
	// LeaseTTL is how long a generate lease stays valid without a renewal
	// before another worker may take the execution over.
	LeaseTTL time.Duration `mapstructure:"lease-ttl"`
	// RuleTimeout bounds one JavaScript rule run.
	RuleTimeout time.Duration `mapstructure:"rule-timeout"`
	// EvaluateSweepInterval is how often pending evaluations left behind by a
	// crash are picked back up.
	EvaluateSweepInterval time.Duration `mapstructure:"evaluate-sweep-interval"`
	Auth                  PlanEvalAuth  `mapstructure:"auth"`
}

// PlanEvalAuth configures RS256 verification of administrator JWTs. Only the
// admin audience is admitted; there is no end-user tier on this service.
type PlanEvalAuth struct {
	Issuer        string `mapstructure:"issuer" validate:"required"`
	AdminAudience string `mapstructure:"admin-audience" validate:"required"`
	PublicKeyPath string `mapstructure:"public-key-path" validate:"required"`
}

// MustLoadPlanEval loads the plan-eval configuration, panicking on any error.
func MustLoadPlanEval() *PlanEvalConfig {
	path := os.Getenv("CONFIG_PATH")
	if path == "" {
		path = DefaultConfigFile
	}
	return MustLoadPlanEvalFrom(path)
}

// MustLoadPlanEvalFrom loads plan-eval configuration from an explicit YAML path.
func MustLoadPlanEvalFrom(path string) *PlanEvalConfig {
	var cfg PlanEvalConfig
	xviper.MustLoadConfig(EnvPrefix, path, &cfg)
	return &cfg
}
