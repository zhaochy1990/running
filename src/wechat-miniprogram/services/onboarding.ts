import { getMyProfile } from './profile';
import { http } from './request';
import { createOrClaimOnboardingSyncSession } from './onboarding-sync';

export interface OnboardingStatus {
  watchReady: boolean;
  profileReady: boolean;
  completed: boolean;
  /** 部署开关：config.yml 的 sync-data-at-onboarding，只关同步、不影响完成。 */
  syncEnabled: boolean;
}

/** 读 onboarding 状态。复用 GET /api/users/me/profile（后端本来就在返回这两块）。 */
export async function getOnboardingStatus(): Promise<OnboardingStatus> {
  const p = await getMyProfile();
  const onb = p.onboarding;
  const syncEnabled = p.features?.sync_data_at_onboarding === true;
  return {
    watchReady: onb?.watch_ready === true,
    profileReady: onb?.profile_ready === true,
    completed: !!onb?.completed_at,
    syncEnabled,
  };
}

/**
 * 标记 onboarding 完成。资料已保存时调用；服务端幂等（已完成返回 already-complete）。
 * 不传 run_id：完成不再需要 pipeline（ADR 0013）。
 */
export async function completeOnboarding(): Promise<void> {
  await http.post<{ state?: string }>('/api/users/me/onboarding/complete', {});
  console.log('[onboarding] 服务端已标记 onboarding 完成');
}


export async function triggerSyncAfterBind(): Promise<void> {
  const status = await getOnboardingStatus();
  if (status.syncEnabled && status.watchReady) {
    await createOrClaimOnboardingSyncSession();
  }
}
