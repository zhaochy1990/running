import { loadConfig } from "@stride/coach-agent";
import { getLogger } from "@stride/common";
import { masterPlanGraph, rollingDeps } from "./app/dependencies.js";
import { createPlanJobHandlers } from "./app/handlers.js";
import { startReconcileTimer } from "./app/reconcile.js";
import { loadWorkerConfig } from "./config.js";
import { coachAgentConfigFiles, workerConfigFiles } from "./configPaths.js";
import { MySqlDataProvider } from "./data/mysqlDataProvider.js";
import { createStridePool } from "./db/mysql.js";
import { resolveWorkerMode } from "./eval/config.js";
import { runEvalWorker } from "./eval/main.js";
import { GoJobClient } from "./goClient/jobClient.js";
import { GoWeeklyPlanClient } from "./goClient/weeklyPlanClient.js";
import { PlanJobDispatcher } from "./job/dispatch.js";
import { PlanJobQueue, RabbitConsumer, RabbitPublisher } from "./queue/rabbit.js";

const logger = getLogger("plan-job/main");

/**
 * Thin entry point: load config → boot infrastructure → wire per-job-type
 * handlers (see `app/`) → run the consumer → shutdown on signal. All business
 * logic lives in `kernel/`, `app/`, and the domain modules.
 */
async function main(): Promise<void> {
  // 启动模式先于一切依赖初始化生效（devops#1047）：测评模式不碰运动员库与 Go internal
  // API，未知模式直接报错退出。
  if (resolveWorkerMode() === "eval") {
    await runEvalWorker();
    return;
  }
  const workerConfig = loadWorkerConfig({ configFiles: workerConfigFiles(import.meta.url) });
  const coachConfig = loadConfig({ configFiles: coachAgentConfigFiles(import.meta.url) });

  const stridePool = createStridePool(workerConfig.strideDatabase);

  // Backoff instead of fail-fast: a rabbitmq Recreate roll is a 15-30s window,
  // and exiting on it hands recovery to k8s crash-loop backoff (#493).
  const queue = await PlanJobQueue.connectWithRetry(workerConfig.amqpUrl);
  await queue.declareTopology(workerConfig.queues);
  const publisher = await RabbitPublisher.create(queue, workerConfig.queues);

  // Job state lives in Go's `jobs` table; the worker reports transitions through
  // the Go internal API rather than writing it (ADR 0033).
  const store = new GoJobClient(workerConfig.goApi.baseUrl, workerConfig.goApi.internalToken);

  const dataProvider = new MySqlDataProvider(stridePool, { goAPI: workerConfig.goApi });
  const weeklyPlanChannel = new GoWeeklyPlanClient(workerConfig.goApi.baseUrl, workerConfig.goApi.internalToken);
  const handlers = createPlanJobHandlers({
    masterGraph: await masterPlanGraph(coachConfig, dataProvider),
    dataProvider,
    rolling: rollingDeps(coachConfig, dataProvider),
    weeklyPlans: weeklyPlanChannel,
    rollingPublish: weeklyPlanChannel,
    jobs: store,
  });

  const dispatcher = new PlanJobDispatcher(store, handlers, publisher, workerConfig.retry, {
    now: () => new Date(),
  });

  const reconcileTimer = startReconcileTimer({
    store,
    queue,
    publisher,
    staleRunningMs: workerConfig.staleRunningMs,
    reconcileIntervalMs: workerConfig.reconcileIntervalMs,
  });

  let closing = false;
  const shutdown = async (signal: string): Promise<void> => {
    if (closing) return;
    closing = true;
    logger.info({ signal }, "plan-job worker shutting down");
    clearInterval(reconcileTimer);
    await publisher.close().catch(() => undefined);
    await queue.close().catch(() => undefined);
    await stridePool.end();
  };
  process.once("SIGINT", () => void shutdown("SIGINT"));
  process.once("SIGTERM", () => void shutdown("SIGTERM"));

  try {
    while (!closing) {
      try {
        await RabbitConsumer.create(queue).run(workerConfig.queues, workerConfig.consumer.prefetch, (message, redelivered) =>
          dispatcher.dispatch(message, redelivered),
        );
      } catch {
        if (closing) break;
        logger.warn("plan-job consumer disconnected, reopening");
        await new Promise((resolve) => setTimeout(resolve, 1000));
      }
    }
  } finally {
    await shutdown("consumer-exit");
  }
}

await main().catch((error: unknown) => {
  logger.error({ error }, "plan-job worker exited with error");
  process.exitCode = 1;
});
