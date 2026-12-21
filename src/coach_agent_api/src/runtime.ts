import { type CoachAgentConfig, createSkillTrialRunner, DataProviderMasterPlanContextProvider, getAgentConfig } from "@stride/coach-agent";
import {
  createStridePool,
  GoJobClient,
  GoWeeklyPlanClient,
  MySqlDataProvider,
  PLAN_JOB_ESTIMATED_DURATIONS_SECONDS,
  PlanJobEnqueuer,
  PlanJobQueue,
  type PlanJobType,
  RabbitPublisher,
} from "@stride/coach-agent-worker";
import { createApp } from "./app.js";
import { createJwtVerifier, fetchAuthPublicKey } from "./auth.js";
import { createActivityFeelWriter } from "./coach/activityFeelWriter.js";
import { CoachInvokerImpl } from "./coach/coachInvoker.js";
import { createAuthOpenidResolver } from "./coach/lotteryOpenid.js";
import { createLotterySyncTrigger } from "./coach/lotterySyncTrigger.js";
import { requestWeek } from "./coach/requestWeek.js";
import type { RollingAttributionDeps } from "./coach/rollingAttribution.js";
import { createRollingScanRunner } from "./coach/rollingScan.js";
import { CoachToolGateway } from "./coach/toolGateway.js";
import type { ApiConfig } from "./dto/config.js";
import { MySqlCoachDataDeleter } from "./persistence/deletion.js";
import { createPersistence, type Persistence } from "./persistence/index.js";
import { MySqlWatchCredentialReader } from "./persistence/watchCredentials.js";
import type { PlanJobKeyLookup, PlanJobsService } from "./routes/planJobs.js";
import { AuthWxacodeClient } from "./routes/shares.js";
import { buildSkillTrialModel } from "./routes/skillTrials.js";

export interface CoachApiRuntime {
  app: ReturnType<typeof createApp>;
  close(): Promise<void>;
}

/** Use the configured inline/file key, otherwise fetch it from the auth-service at startup. */
async function resolvePublicKeyPem(auth: ApiConfig["auth"]): Promise<string> {
  if (auth.publicKeyPem) {
    return auth.publicKeyPem;
  }
  if (!auth.authServiceUrl) {
    throw new Error("auth.public_key_pem, auth.public_key_path, or auth.auth_service_url must be configured");
  }
  return fetchAuthPublicKey(auth.authServiceUrl);
}

/** Compose API-owned adapters and release partial resources if startup fails. */
export async function createCoachApiRuntime(apiConfig: ApiConfig, coachConfig: CoachAgentConfig): Promise<CoachApiRuntime> {
  const dataProvider = MySqlDataProvider.create(apiConfig.strideDatabase, apiConfig.goApi);
  // 抽奖绑表硬校验（#865）直读 stride 库 provider_credentials（只读），
  // 与 dataProvider 同一配置源；独立小池，关闭时一并释放。
  const watchPool = createStridePool(apiConfig.strideDatabase);
  let persistence: Persistence | undefined;
  // connectWithRetry (#726): a pod (re)built during a rabbitmq Recreate gap
  // must wait out the broker instead of exiting into CrashLoopBackOff — this
  // is the user-facing coach API, unavailable means coach chat is down.
  const planJobQueue = await PlanJobQueue.connectWithRetry(apiConfig.planJobs.amqpUrl);
  let planJobPublisher: RabbitPublisher | undefined;
  const closeQueue = async () => {
    try {
      await planJobPublisher?.close();
    } finally {
      await planJobQueue.close();
    }
  };
  try {
    const qaSkills = apiConfig.qaSkills;
    persistence = await createPersistence(apiConfig.persistenceDatabase, {
      turnLockWaitSeconds: apiConfig.turnLock.waitSeconds,
      ...(qaSkills ? { skillBindings: { resolve: async () => ({ version: qaSkills.version, skills: qaSkills.skills }) } } : {}),
    });
    // #585：master-plan 生成不落库，卡片带 content+apply_token 由用户「应用」
    // 时落库——coach 侧计划写依赖清零。
    const gateway = apiConfig.toolGateway ? new CoachToolGateway(apiConfig.toolGateway) : undefined;
    const gatewayVersions = apiConfig.toolGateway?.versions;
    const coachData = gateway?.bindDataProvider(dataProvider) ?? dataProvider;
    const feelWriter = gateway && gatewayVersions?.set_activity_feel ? gateway : createActivityFeelWriter(apiConfig.goApi);
    const coachInvoker = new CoachInvokerImpl(
      coachData,
      coachConfig,
      persistence,
      feelWriter,
      gateway,
      gateway && qaSkills ? gateway.skillReader() : undefined,
      gateway && qaSkills ? gateway.packGateway() : undefined,
    );

    // Deterministic plan-job enqueue (ADR 0030): store-first via the worker's
    // domain engine. The store is the Go job API (ADR 0033) — Go owns the `jobs`
    // row, so the coach API persists state through it and owns only the broker
    // pointer, exactly as Go's own StoreEnqueuer does for its queues.
    await planJobQueue.declareTopology(apiConfig.planJobs.queues);
    planJobPublisher = await RabbitPublisher.create(planJobQueue, apiConfig.planJobs.queues);
    const planJobStore = new GoJobClient(apiConfig.goApi.baseUrl, apiConfig.goApi.internalToken);
    const enqueuer = new PlanJobEnqueuer(planJobStore, planJobPublisher);
    const enqueuePlanJob = ({ userId, jobType, inputJson, idempotencyKey }: Parameters<PlanJobsService["enqueue"]>[0]) =>
      enqueuer.enqueue(
        {
          jobType,
          userId,
          inputJson,
          ...(idempotencyKey !== undefined ? { idempotencyKey } : {}),
        },
        PLAN_JOB_ESTIMATED_DURATIONS_SECONDS[jobType as PlanJobType],
      );
    const planJobs: PlanJobsService & PlanJobKeyLookup = {
      enqueue: enqueuePlanJob,
      // The row is Go's, so the ownership check is ours: a job id alone must not
      // let one athlete read another's job through this route.
      get: async (userId, jobId) => {
        const job = await planJobStore.get(jobId);
        return job !== null && job.userId === userId ? job : null;
      },
      findByKey: async (userId, idempotencyKey) => {
        const job = await planJobStore.getByIdempotencyKey(userId, idempotencyKey);
        return job !== null && job.userId === userId ? job : null;
      },
    };

    const factsProvider = new DataProviderMasterPlanContextProvider(dataProvider);
    const weeklyPlans = new GoWeeklyPlanClient(apiConfig.goApi.baseUrl, apiConfig.goApi.internalToken);
    const rollingAttribution: RollingAttributionDeps | undefined = gateway === undefined ? undefined : { gateway: coachData, weeklyPlans };
    await coachInvoker.initialize(
      gateway
        ? (userId, day, target, mode, binding) =>
            requestWeek(
              {
                gateway,
                weeklyPlans,
                planJobs,
                latestCompute: planJobStore.latestCompute.bind(planJobStore),
                loadFacts: factsProvider.loadRollingFacts.bind(factsProvider),
                loadSnapshot: factsProvider.loadSnapshot.bind(factsProvider),
              },
              userId,
              day,
              target,
              undefined,
              { mode, binding },
            )
        : undefined,
    );

    const jwtVerifier = createJwtVerifier({
      publicKeyPem: await resolvePublicKeyPem(apiConfig.auth),
      issuer: apiConfig.auth.issuer,
      ...(apiConfig.auth.audience ? { audience: apiConfig.auth.audience } : {}),
      ...(apiConfig.auth.adminAudience ? { adminAudience: apiConfig.auth.adminAudience } : {}),
    });
    // #858 夜检扫描：active v3 枚举走 dataProvider（只读），周行走 Go 内部通道，
    // 投递复用 planJobs 的 enqueuer（store-first，幂等键防重投）。token 未配置时
    // 不挂端点（配置即生效）。
    const rollingScan =
      apiConfig.internal.token !== ""
        ? {
            scan: createRollingScanRunner({
              store: dataProvider,
              findByKey: planJobs.findByKey,
              weeklyPlans,
              enqueue: async (input) => {
                const receipt = await enqueuePlanJob(input);
                if (receipt.published) return "published";
                const existing = await planJobStore.get(receipt.jobId);
                if (existing === null || existing.errorCode === "publish_failed") throw new Error("rolling scan job was not published");
                return "existing";
              },
            }),
            internalToken: apiConfig.internal.token,
          }
        : undefined;
    return {
      app: createApp({
        jwtVerifier,
        turnCoordinator: persistence.turnCoordinator,
        coachInvoker: coachInvoker,
        ...(apiConfig.skillTrials
          ? {
              skillTrials: {
                ...apiConfig.skillTrials,
                run: createSkillTrialRunner(buildSkillTrialModel(getAgentConfig(coachConfig, "qa"))),
              },
            }
          : {}),
        checkpointer: persistence.checkpointer,
        strengthReviewRecords: dataProvider,
        // #891 聊天内绑赛：续轮从线程持久层回填 race target。
        threadRaceTargets: persistence.threadRaceTargets,
        planJobs,
        ...(rollingAttribution !== undefined ? { rollingAttribution } : {}),
        ...(rollingScan ? { rollingScan } : {}),
        coachDataDeleter: new MySqlCoachDataDeleter(persistence.pool),
        // #863 抽奖活动配置域：admin CRUD + 落地页公开读取。
        lottery: persistence.lottery,
        // #865 抽奖核心：draw / my-result（绑表硬校验 + fail-soft 全量同步触发）。
        lotteryDraw: {
          store: persistence.lottery,
          watch: new MySqlWatchCredentialReader(watchPool),
          sync: createLotterySyncTrigger(apiConfig.goApi),
        },
        // #866 核销域：staff openid resolver 未配置（endpoint 为空）时不挂——
        // 端点整体 503，auth-service 内部端点上线后配置即生效。
        lotteryVerify: {
          store: persistence.lottery,
          ...(apiConfig.lottery.staffOpenidEndpoint !== "" && apiConfig.lottery.staffOpenidInternalToken !== ""
            ? {
                openid: createAuthOpenidResolver({
                  endpoint: apiConfig.lottery.staffOpenidEndpoint,
                  internalToken: apiConfig.lottery.staffOpenidInternalToken,
                }),
              }
            : {}),
        },
        // #867 staff 白名单管理 + 数据看板（漏斗读 + 公开埋点 ping）。
        lotteryStaff: persistence.lotteryStaff,
        lotteryFunnel: persistence.lotteryFunnel,
        // #715 分享服务：wxacode 未配置（base_url 为空）时不挂客户端——创建
        // 端 fail-soft 落 wxacode_url NULL，P1 auth 端点上线后配置即生效。
        coachShares: {
          store: persistence.shares,
          ...(apiConfig.share.wxacodeBaseUrl !== "" && apiConfig.share.wxacodeInternalToken !== ""
            ? {
                wxacode: new AuthWxacodeClient({
                  baseUrl: apiConfig.share.wxacodeBaseUrl,
                  internalToken: apiConfig.share.wxacodeInternalToken,
                  page: apiConfig.share.wxacodePage,
                  envVersion: apiConfig.share.wxacodeEnvVersion,
                }),
              }
            : {}),
        },
      }),
      close: () => Promise.all([dataProvider.close(), watchPool.end(), persistence?.close(), closeQueue()]).then(() => undefined),
    };
  } catch (error) {
    await Promise.allSettled([dataProvider.close(), watchPool.end(), ...(persistence ? [persistence.close()] : []), closeQueue()]);
    throw error;
  }
}
