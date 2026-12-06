// Onboarding 单页三步：资料（必填） → 绑表（可跳过） → 同步（可跳过）。
//
// **完成 onboarding 只发生在第一步**：资料保存成功后立即调 complete（ADR 0013）。
// 后两步是可选动作 —— 跳过它们不影响"已完成"，只影响有没有数据可看。
//
// 落点每次 onShow 重算，所以续跑是天然的：小程序必然会在长时间同步中途被杀，
// 每次回来都按 profile_ready / watch_ready 重新落到该去的那一步。
// 资料已齐但完成标记没写上（比如上次 complete 请求失败）会补一次，自愈。
//
import { completeOnboarding, getOnboardingStatus } from '../../services/onboarding';
import {
  createOrClaimOnboardingSyncSession,
  getOnboardingSyncSession,
  isNoWatchProvider,
  isOnboardingSyncDisabled,
  retryOnboardingSyncSession,
  type OnboardingSyncView,
} from '../../services/onboarding-sync';
import { postMyProfile, updateProfile, uploadAvatar } from '../../services/profile';
import { watchLogin, type WatchProvider } from '../../services/watch';
import { SESSION_POLL_MS, gapText, recentProgressText, sessionStepTexts } from '../../utils/onboardingSession';
import { getActivities } from '../../services/activities';
import {
  AGE_OPTIONS,
  AGE_VALUES,
  SEX_OPTIONS,
  SEX_VALUES,
  missingProfileFields,
  type ProfileInput,
} from '../../utils/profileFields';
import { shanghaiToday } from '../../utils/date';
import { friendlyApiError, friendlyMessage } from '../../utils/friendlyError';
import { logger } from '../../utils/logger';
import { sanitizeRedirect } from '../../utils/redirect';
import { userStore } from '../../store/index';
import { defaultShareAppMessage, defaultShareTimeline } from '../../utils/share';

type Step = 'loading' | 'profile' | 'watch' | 'sync' | 'ready';

type SessionPhase = 'creating' | 'adopting' | 'preparing';

/** 等 recent_data（近 90 天活动+健康）就绪的软上限：超时放行进首页，绝不无限等
 * （厂商慢/数据量大时由后台继续补，实测 3 年历史用户 ~23s）。 */
const RECENT_DATA_WAIT_MS = 90_000;

/** preparing 进度：recent_raw 实际覆盖天数占目标窗口（90 自然日）的比例。
 * 未就绪时封顶 95%——不显示满格却还停在等待页；无观察值时 0（条为空）。
 * 这是服务端上报事实（observed/target 窗口）的整形，不做客户端预估。 */
function recentRawPercent(view: OnboardingSyncView): number {
  const stage = view.stages.find((s) => s.stage === 'recent_raw');
  if (!stage || !stage.target_from || !stage.target_to) return 0;
  const day = (v: string) => Date.parse(`${v}T00:00:00Z`) / 86_400_000;
  const total = day(stage.target_to) - day(stage.target_from) + 1;
  if (total <= 0 || !stage.observed_from || !stage.observed_to) return 0;
  const covered = Math.min(day(stage.observed_to) - day(stage.observed_from) + 1, total);
  if (covered <= 0) return 0;
  return Math.min(95, Math.round((covered / total) * 100));
}

const REGION_OPTIONS = ['中国区', '国际区'];

interface OnboardingPageData {
  step: Step;
  // —— 资料步 ——
  avatarUrl: string;
  nickname: string;
  sexIndex: number;
  sexOptions: string[];
  dob: string;
  today: string;
  heightCm: string;
  weightKg: string;
  ageIndex: number;
  ageOptions: string[];
  saving: boolean;
  formError: string;
  // —— 绑表步 ——
  provider: WatchProvider | null;
  email: string;
  password: string;
  regionIndex: number;
  regionOptions: string[];
  connecting: boolean;
  watchError: string;
  // —— 同步步 ——
  syncError: string;
  // —— session 模式提交步文案（sessionStepTexts 产出，WXML 只渲染不拼逻辑）——
  sessionTitle: string;
  sessionSubtitle: string;
  sessionProgressText: string;
  /** 失败时的重试按钮文案；进行中为空串（按钮不渲染） */
  sessionRetryLabel: string;
  sessionPercent: number;
}

interface OnboardingPageHandlers {
  onShareAppMessage(): WechatMiniprogram.Page.ICustomShareContent;
  onShareTimeline(): WechatMiniprogram.Page.ICustomTimelineContent;
  onShow(): void;
  onUnload(): void;
  refresh(): Promise<void>;
  // 资料步
  onChooseAvatar(e: WechatMiniprogram.CustomEvent<{ avatarUrl: string }>): Promise<void>;
  onNicknameInput(e: WechatMiniprogram.Input): void;
  onSexChange(e: { detail: { value: number } }): void;
  onDobChange(e: { detail: { value: string } }): void;
  onHeightInput(e: WechatMiniprogram.Input): void;
  onWeightInput(e: WechatMiniprogram.Input): void;
  onAgeChange(e: { detail: { value: number } }): void;
  onSaveProfile(): Promise<void>;
  markComplete(): Promise<void>;
  // 绑表步
  onSelectProvider(e: WechatMiniprogram.TouchEvent): void;
  onEmailInput(e: WechatMiniprogram.Input): void;
  onPasswordInput(e: WechatMiniprogram.Input): void;
  onRegionChange(e: { detail: { value: number } }): void;
  onConnect(): Promise<void>;
  onSkipWatch(): void;
  // 同步步
  onRetrySync(): Promise<void>;
  currentUserId(): string;
  goHome(): void;
  applySessionSync(retry?: boolean): Promise<void>;
  waitForSessionShellReady(): void;
  waitForRecentData(): void;
  cancelSessionPoll(): void;
  enterHomeAfterSession(): void;
  applySessionStepTexts(phase: SessionPhase, errorMode: 'create' | 'sync', hasError: boolean): void;

  _sessionTimer?: ReturnType<typeof setTimeout> | null;
  /** session 轮询代数：新的 applySessionSync / cancelSessionPoll 使旧的异步链失效。 */
  _sessionGen?: number;
  /** 登录流程带回的回跳目标（sanitizeRedirect 已校验），空/undefined = 默认回 coach 首页 */
  _redirect?: string;
}

Page<OnboardingPageData, OnboardingPageHandlers>({
  onShareAppMessage: defaultShareAppMessage,
  onShareTimeline: defaultShareTimeline,
  data: {
    step: 'loading',
    avatarUrl: '',
    nickname: '',
    sexIndex: 0,
    sexOptions: SEX_OPTIONS,
    dob: '',
    today: shanghaiToday(),
    heightCm: '',
    weightKg: '',
    ageIndex: 0,
    ageOptions: AGE_OPTIONS,
    saving: false,
    formError: '',
    provider: null,
    email: '',
    password: '',
    regionIndex: 0,
    regionOptions: REGION_OPTIONS,
    connecting: false,
    watchError: '',
    syncError: '',
    sessionTitle: '',
    sessionSubtitle: '',
    sessionProgressText: '',
    sessionRetryLabel: '',
    sessionPercent: 0,
  },

  onLoad(options: Record<string, string | undefined>) {
    this._redirect = sanitizeRedirect(options.redirect);
  },

  onShow() {
    void this.refresh();
  },

  onUnload() {
    this.cancelSessionPoll();
  },

  currentUserId(): string {
    return userStore.getState().user?.id || '';
  },

  cancelSessionPoll() {
    // 代数 +1 让在途 GET 的回调作废；timer 清掉轮询即停。
    this._sessionGen = (this._sessionGen || 0) + 1;
    if (this._sessionTimer) {
      clearTimeout(this._sessionTimer);
      this._sessionTimer = null;
    }
  },

  goHome() {
    // 从登录流程带 redirect 进来时优先回跳目标页（issue #702）
    if (this._redirect) {
      wx.reLaunch({ url: this._redirect });
      return;
    }
    wx.switchTab({ url: '/pages/coach/coach' });
  },

  // 唯一的落点决策：每次进页面都按服务端状态重算该停在哪一步。
  async refresh() {
    this.cancelSessionPoll();
    this.setData({ step: 'loading', formError: '', watchError: '', syncError: '' });

    let status: Awaited<ReturnType<typeof getOnboardingStatus>>;
    try {
      status = await getOnboardingStatus();
    } catch (err) {
      console.error('[onboarding] 读取状态失败:', err);
      this.setData({ step: 'profile', formError: '加载失败，请检查网络后重试' });
      return;
    }

    if (!status.profileReady) {
      this.setData({ step: 'profile' });
      return;
    }
    // 资料齐了但完成标记没写上（上次 complete 失败 / 在别的端没走完）→ 补一次，自愈。
    if (!status.completed) {
      await this.markComplete();
    }
    if (!status.watchReady) {
      this.setData({ step: 'watch' });
      return;
    }

    if (!status.syncEnabled || !this.currentUserId()) {
      this.setData({ step: 'ready' });
      return;
    }
    await this.applySessionSync();
  },

  // --- 资料步 ---

  async onChooseAvatar(e: WechatMiniprogram.CustomEvent<{ avatarUrl: string }>) {
    const temp = e.detail.avatarUrl;
    if (!temp || this.data.saving) return;
    this.setData({ saving: true, formError: '' });
    try {
      // 头像二进制走 COS，库里只存 URL（AGENTS.md 存储范围规则）；与资料页同一条路径。
      const url = await uploadAvatar(temp);
      await updateProfile({ avatar_url: url });
      this.setData({ avatarUrl: url, saving: false });
      console.log('[onboarding] 微信头像已上传');
    } catch (err) {
      logger.error('avatar save fail (onboarding)', err instanceof Error ? err.message : String(err));
      this.setData({
        saving: false,
        formError: friendlyApiError(err, '头像上传失败，请重试'),
      });
    }
  },

  onNicknameInput(e: WechatMiniprogram.Input) {
    this.setData({ nickname: e.detail.value, formError: '' });
  },

  onSexChange(e: { detail: { value: number } }) {
    this.setData({ sexIndex: Number(e.detail.value) || 0, formError: '' });
  },

  onDobChange(e: { detail: { value: string } }) {
    this.setData({ dob: e.detail.value, formError: '' });
  },

  onHeightInput(e: WechatMiniprogram.Input) {
    this.setData({ heightCm: e.detail.value, formError: '' });
  },

  onWeightInput(e: WechatMiniprogram.Input) {
    this.setData({ weightKg: e.detail.value, formError: '' });
  },

  onAgeChange(e: { detail: { value: number } }) {
    this.setData({ ageIndex: Number(e.detail.value) || 0, formError: '' });
  },

  async onSaveProfile() {
    if (this.data.saving) return;
    const input: ProfileInput = {
      display_name: this.data.nickname.trim(),
      dob: this.data.dob,
      sex: SEX_VALUES[this.data.sexIndex],
      height_cm: Number(this.data.heightCm),
      weight_kg: Number(this.data.weightKg),
      running_age_range: AGE_VALUES[this.data.ageIndex] || 'unknown',
    };
    const missing = missingProfileFields(input);
    if (missing.length) {
      this.setData({ formError: `还差：${missing.join('、')}` });
      return;
    }

    this.setData({ saving: true, formError: '' });
    try {
      // 整表 POST：数据面建立 profile（并置 profile_ready），顺带把 display_name
      // 镜像到 auth-service 的 name（ADR 0013）。
      await postMyProfile(input);
      console.log('[onboarding] 资料已保存');
      await this.markComplete();
      // 重新算落点：正常进绑表步；若其实已经绑过表，会直接落到同步步。
      await this.refresh();
    } catch (err) {
      console.error('[onboarding] 保存资料失败:', err);
      this.setData({
        saving: false,
        formError: friendlyApiError(err, '保存失败，请重试'),
      });
      return;
    }
    this.setData({ saving: false });
  },

  // 完成只依赖资料，且服务端幂等。失败不打断流程（进页面时会重试）—— 但必须留痕，
  // 否则"填了资料却没完成"会变成静默故障。
  async markComplete() {
    try {
      await completeOnboarding();
    } catch (err) {
      console.error('[onboarding] 标记完成失败（下次进页面会重试）:', err);
    }
  },

  // --- 绑表步 ---

  onSelectProvider(e: WechatMiniprogram.TouchEvent) {
    const provider = e.currentTarget.dataset.provider as WatchProvider;
    if (provider !== 'coros' && provider !== 'garmin') return;
    this.setData({ provider, watchError: '' });
  },

  onEmailInput(e: WechatMiniprogram.Input) {
    this.setData({ email: e.detail.value, watchError: '' });
  },

  onPasswordInput(e: WechatMiniprogram.Input) {
    this.setData({ password: e.detail.value, watchError: '' });
  },

  onRegionChange(e: { detail: { value: number } }) {
    this.setData({ regionIndex: Number(e.detail.value) || 0, watchError: '' });
  },

  async onConnect() {
    const { provider, email, password, connecting } = this.data;
    if (connecting) return;
    if (!provider) {
      this.setData({ watchError: '请先选择手表品牌' });
      return;
    }
    if (!email.trim() || !password.trim()) {
      this.setData({ watchError: '请填写账号与密码' });
      return;
    }

    this.setData({ connecting: true, watchError: '' });
    try {
      await watchLogin(
        provider,
        email.trim(),
        password,
        this.data.regionIndex === 1 ? 'global' : 'cn',
      );
      console.log('[onboarding] 手表绑定成功');
      wx.showToast({ title: '绑定成功', icon: 'success' });
      this.setData({ connecting: false, password: '' });
      const userId = this.currentUserId();
      if (!userId) {
        this.setData({ step: 'ready' });
        return;
      }
      await this.applySessionSync();
    } catch (err) {
      this.setData({
        connecting: false,
        watchError: friendlyApiError(err, '绑定失败，请重试', {
          statusMessages: {
            // 后端为防账号枚举把 provider 认证失败统一塌缩成 400（users.go
            // watchLogin），400 即「账号/密码/地区不对」的准确信号；上游原始
            // 英文消息只在服务端日志与 [http] 响应体里。
            400: '手表账号或密码错误，请核对账号、密码与地区后重试',
          },
        }),
      });
    }
  },

  onSkipWatch() {
    this.goHome();
  },

  // --- 同步步 ---

  async applySessionSync(retry = false) {
    this.cancelSessionPoll();
    this.setData({
      step: 'sync',
      syncError: '',
      sessionPercent: 0,
    });
    this.applySessionStepTexts('creating', retry ? 'sync' : 'create', false);

    let view: OnboardingSyncView;
    try {
      view = retry ? await retryOnboardingSyncSession() : await createOrClaimOnboardingSyncSession();
    } catch (err) {
      if (isOnboardingSyncDisabled(err)) {
        this.setData({ step: 'ready' });
        return;
      }
      if (isNoWatchProvider(err)) {
        // 能力标志不满足（绑表状态在提交前变了）→ 回绑表步。
        this.setData({ step: 'watch' });
        return;
      }
      console.error('[onboarding] 创建/重试同步 session 失败:', err);
      const errorMode = retry ? 'sync' : 'create';
      this.applySessionStepTexts('creating', errorMode, true);
      this.setData({ syncError: retry ? '重试失败，请稍后再试' : '同步任务创建失败，请重试' });
      return;
    }

    if (view.shell_ready) {
      // shell_ready 即 session+派发记录已持久化；再等近 90 天数据就绪才进首页
      // （已就绪——如 retry 场景——直接进）。分析/历史/辅助独立就绪，不在此等。
      const rd = view.readiness.recent_data;
      if (rd === 'ready' || rd === 'ready_with_gaps') {
        this.enterHomeAfterSession();
        return;
      }
      this.applySessionStepTexts('preparing', 'sync', false);
      this.waitForRecentData();
      return;
    }
    this.applySessionStepTexts('adopting', 'create', false);
    this.waitForSessionShellReady();
  },

  // session 提交步文案统一从这里出（sessionStepTexts 纯函数，自检覆盖）。
  applySessionStepTexts(phase: SessionPhase, errorMode: 'create' | 'sync', hasError: boolean) {
    const texts = sessionStepTexts(phase, errorMode, hasError);
    this.setData({
      sessionTitle: texts.title,
      sessionSubtitle: texts.subtitle,
      sessionProgressText: texts.progressText,
      sessionRetryLabel: texts.retryLabel,
    });
  },

  waitForSessionShellReady() {
    const gen = this._sessionGen || 0;
    const tick = async () => {
      if ((this._sessionGen || 0) !== gen) return; // 已被新的提交/卸载取代
      try {
        const view = await getOnboardingSyncSession();
        if ((this._sessionGen || 0) !== gen) return;
        if (view.shell_ready) {
          this.applySessionStepTexts('preparing', 'sync', false);
          this.waitForRecentData();
          return;
        }
        if (view.state === 'failed') {
          // 接管期间链路判了失败：如实展示（区别于创建失败），重试走 retry 只恢复失败项。
          console.error('[onboarding] session 接管期间失败:', view.error);
          this.applySessionStepTexts('adopting', 'sync', true);
          this.setData({ syncError: friendlyMessage(view.error, '同步失败，请重试') });
          return;
        }
      } catch (err) {
        if ((this._sessionGen || 0) !== gen) return;
        if (isOnboardingSyncDisabled(err)) {
          this.setData({ step: 'ready' });
          return;
        }
        console.warn('[onboarding] 查询 session 状态暂时失败，继续轮询');
      }
      this._sessionTimer = setTimeout(() => void tick(), SESSION_POLL_MS);
    };
    void tick();
  },

  // shell_ready 之后、进首页之前等 recent_data（近 90 天活动+健康）就绪
  // （ready / ready_with_gaps）。只等这一项：分析/历史/辅助是独立就绪状态，
  // 后台继续补，不阻塞进入。RECENT_DATA_WAIT_MS 软超时后放行进首页。
  waitForRecentData() {
    const gen = this._sessionGen || 0;
    const deadline = Date.now() + RECENT_DATA_WAIT_MS;
    const tick = async () => {
      if ((this._sessionGen || 0) !== gen) return; // 已被新的提交/卸载取代
      let view: OnboardingSyncView | null = null;
      try {
        view = await getOnboardingSyncSession();
      } catch (err) {
        if ((this._sessionGen || 0) !== gen) return;
        if (isOnboardingSyncDisabled(err)) {
          this.enterHomeAfterSession();
          return;
        }
        console.warn('[onboarding] 查询 recent_data 状态暂时失败，继续轮询');
      }
      if (view && (this._sessionGen || 0) === gen) {
        const rd = view.readiness.recent_data;
        if (rd === 'ready' || rd === 'ready_with_gaps') {
          this.enterHomeAfterSession();
          return;
        }
        // preparing 进度条：recent_raw 覆盖比例（服务端事实整形，封顶 95）。
        this.setData({ sessionPercent: recentRawPercent(view) });
        // 进度文案显示同步前锋的具体活动名。提交为新→旧（11-17 拍板）：最新的
        // 先落库，移动边是最旧已落库日（observed_from）；取该日一条活动展示。
        const recentStage = view.stages.find((s) => s.stage === 'recent_raw');
        const attemptGap = recentStage?.gaps?.find((gap) => gap.kind === 'transient' || gap.kind === 'unavailable');
        if (attemptGap) this.setData({ sessionProgressText: gapText(attemptGap) });
        const frontierDay = recentStage?.observed_from || recentStage?.target_from;
        if (frontierDay && !attemptGap) {
          const userId = this.currentUserId();
          if (userId) {
            getActivities(userId, { limit: 1, dateFrom: frontierDay, dateTo: frontierDay })
              .then((res) => {
                if ((this._sessionGen || 0) !== gen) return;
                const first = res.activities[0];
                if (first) this.setData({ sessionProgressText: recentProgressText(first) });
              })
              .catch(() => {
                /* 读失败不影响等待：保持阶段级文案即可 */
              });
          }
        }
        if (view.state === 'failed') {
          // 近期链路判了失败：如实展示并允许重试（只恢复失败项）。
          console.error('[onboarding] 等 recent_data 期间链路失败:', view.error);
          this.applySessionStepTexts('preparing', 'sync', true);
          this.setData({ syncError: attemptGap ? gapText(attemptGap) : friendlyMessage(view.error, '同步失败，请重试') });
          return;
        }
      }
      if (Date.now() >= deadline) {
        // 软超时：放行进首页，近期剩余部分与历史数据后台继续补齐，不影响使用。
        console.warn('[onboarding] 等待 recent_data 超时，放行进首页（后台继续）');
        this.enterHomeAfterSession();
        return;
      }
      this._sessionTimer = setTimeout(() => void tick(), SESSION_POLL_MS);
    };
    void tick();
  },

  enterHomeAfterSession() {
    this.cancelSessionPoll();
    this.goHome();
  },

  async onRetrySync() {
    await this.applySessionSync(true);
  },
});
