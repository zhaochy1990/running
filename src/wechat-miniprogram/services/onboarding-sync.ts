import { ApiError, http } from './request';

/** GET/POST /api/users/me/onboarding/sync（user-tier "me"，客户端不能指定他人）。 */
const SESSION_ENDPOINT = '/api/users/me/onboarding/sync';

// —— 服务端 View 契约（Go internal/onboardingsync.View；与 Web frontend/src/api.ts 对齐）——

/** 单阶段就绪度（服务端按上报覆盖推导，客户端只展示、不自行推断）。 */
export type OnboardingSyncReadiness =
  | 'not_started'
  | 'pending'
  | 'running'
  | 'ready'
  | 'ready_with_gaps'
  | 'failed'
  | 'partial'
  | 'unavailable';

/** 合法缺测（厂商实际没有的数据），与「待抓取失败」语义不同，展示必须区分。 */
export interface OnboardingSyncStageGap {
  from: string;
  to: string;
  kind?: 'empty' | 'transient' | 'unavailable';
  channel?: string;
  health_history_days?: number;
  range_estimated?: boolean;
  reason?: string;
}

export interface OnboardingSyncStageView {
  stage: string;
  status: string;
  readiness: OnboardingSyncReadiness;
  target_from: string;
  target_to: string;
  scanned_from?: string | null;
  scanned_to?: string | null;
  observed_from?: string | null;
  observed_to?: string | null;
  gaps?: OnboardingSyncStageGap[];
  job_id?: string | null;
  error?: string | null;
}

export interface OnboardingSyncView {
  session_id: string;
  state: string;
  /** session 与可靠派发记录均已持久化；true 之前 UI 不得声称后台正在同步。 */
  shell_ready: boolean;
  provider: string;
  binding_revision: number;
  anchor_day: string;
  initial_run_id?: string;
  backfill_run_id?: string;
  retry_count: number;
  historical_analysis_reason?: string;
  historical_analysis_poll?: boolean;
  error?: string | null;
  stages: OnboardingSyncStageView[];
  readiness: {
    shell_ready: boolean;
    recent_data: OnboardingSyncReadiness;
    recent_analysis: OnboardingSyncReadiness;
    extended_data: OnboardingSyncReadiness;
    historical_data: OnboardingSyncReadiness;
    historical_analysis: OnboardingSyncReadiness;
    auxiliary: OnboardingSyncReadiness;
  };
  created_at: string;
  updated_at: string;
}

export function getOnboardingSyncSession(): Promise<OnboardingSyncView> {
  return http.get<OnboardingSyncView>(SESSION_ENDPOINT);
}

/** 创建或认领当前用户当前绑定的 session（幂等；唯一客户端输入是 retry）。 */
export function createOrClaimOnboardingSyncSession(): Promise<OnboardingSyncView> {
  return http.post<OnboardingSyncView>(SESSION_ENDPOINT, {});
}

/** 显式重试：只重新派发未完成的工作，已成功范围复用凭据不重拉。 */
export function retryOnboardingSyncSession(): Promise<OnboardingSyncView> {
  return http.post<OnboardingSyncView, { retry: boolean }>(SESSION_ENDPOINT, { retry: true });
}

export function isOnboardingSyncDisabled(err: unknown): boolean {
  return err instanceof ApiError && err.statusCode === 403 && err.code === 'sync_disabled';
}

/** 409 no_watch_provider：能力标志不满足（没绑表），应回绑表步而不是报错。 */
export function isNoWatchProvider(err: unknown): boolean {
  return err instanceof ApiError && err.statusCode === 409 && err.code === 'no_watch_provider';
}

/** 404：还没有 session（没走过 session 流程的老用户 / 尚未提交），状态卡静默隐藏。 */
export function isNoSession(err: unknown): boolean {
  return err instanceof ApiError && err.statusCode === 404;
}
