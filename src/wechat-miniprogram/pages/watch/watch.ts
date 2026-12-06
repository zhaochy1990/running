// 手表管理页 —— 绑定 / 解绑（镜像 Web 端 WatchPage 的交互）。
import {
  getWatchInfo,
  watchLogin,
  disconnectWatch,
  type WatchInfo,
  type WatchProvider,
} from '../../services/watch';
import {
  getOnboardingSyncSession,
  isNoSession,
  isOnboardingSyncDisabled,
  retryOnboardingSyncSession,
  type OnboardingSyncView,
} from '../../services/onboarding-sync';
import {
  canRetryOnboardingSync,
  historicalAnalysisLabel,
  isSessionTerminal,
  SESSION_POLL_MS,
  toSyncStatusViewModel,
  type SyncStageRow,
} from '../../utils/onboardingSession';
import { ApiError } from '../../services/request';
import { triggerSyncAfterBind } from '../../services/onboarding';
import { userStore } from '../../store/index';
import { fmtShanghaiMdHm } from '../../utils/format';
import { sanitizeRedirect } from '../../utils/redirect';
import { defaultShareAppMessage, defaultShareTimeline } from '../../utils/share';

interface WatchPageData {
  statusBarHeight: number;
  /** 栈深>1 顶栏显示返回箭头；=1（冷开分享卡直达）显示回主页的小房子 */
  canBack: boolean;
  contentPaddingTop: number;
  loading: boolean;
  watch: WatchInfo;
  /** last_sync_at 的展示串（上海 MM-DD HH:mm）—— wxml 不直接渲染原始 ISO。 */
  lastSyncText: string;
  historicalAnalysisText: string;
  syncStatusText: string;
  syncStages: SyncStageRow[];
  syncDetailsOpen: boolean;
  syncCanRetry: boolean;
  syncRetrying: boolean;
  syncRetryError: string;
  connected: boolean;
  error: string;
  success: string;
  connectProvider: WatchProvider | null;
  email: string;
  password: string;
  region: 'cn' | 'global';
  regionIndex: number;
  regionOptions: string[];
  connecting: boolean;
  disconnecting: boolean;
  showDisconnectConfirm: boolean;
}

interface WatchPageHandlers {
  onShareAppMessage(): WechatMiniprogram.Page.ICustomShareContent;
  onShareTimeline(): WechatMiniprogram.Page.ICustomTimelineContent;
  /** query.provider 可选：由 onboarding 引导页带过来，直接进该品牌的登录表单。 */
  onLoad(query: Record<string, string | undefined>): void;
  onShow(): void;
  onHide(): void;
  onUnload(): void;
  pollHistoricalAnalysis(generation: number): Promise<void>;
  stopHistoricalAnalysisPoll(): void;
  _historicalGeneration?: number;
  _historicalTimer?: ReturnType<typeof setTimeout>;
  fetchWatch(): Promise<void>;
  toggleSyncDetails(): void;
  applySyncView(view: OnboardingSyncView, generation: number): void;
  onRetrySync(): Promise<void>;
  onBack(): void;
  onSelectProvider(e: WechatMiniprogram.TouchEvent): void;
  onBackToProviders(): void;
  onEmailInput(e: WechatMiniprogram.Input): void;
  onPasswordInput(e: WechatMiniprogram.Input): void;
  onRegionChange(e: { detail: { value: number } }): void;
  onConnect(): Promise<void>;
  onDisconnectTap(): void;
  onCancelDisconnect(): void;
  onConfirmDisconnect(): Promise<void>;
  /** 绑定成功后的回跳目标（sanitizeRedirect 已校验的完整 path+query），空串 = 无回跳，走默认 onboarding */
  _redirect?: string;
}

function statusBarHeight(): number {
  try {
    return wx.getWindowInfo().statusBarHeight || 0;
  } catch {
    return wx.getSystemInfoSync().statusBarHeight || 0;
  }
}

function contentPaddingTopRpx(): number {
  let statusPx = statusBarHeight();
  let width = 375;
  try {
    const win = wx.getWindowInfo();
    statusPx = win.statusBarHeight;
    width = win.windowWidth || 375;
  } catch {
    const sys = wx.getSystemInfoSync();
    statusPx = sys.statusBarHeight;
    width = sys.windowWidth || 375;
  }
  return Math.round((statusPx * 750) / width) + 128 + 24;
}

const REGION_OPTIONS = ['中国区', '国际区'];
const EMPTY_WATCH: WatchInfo = {
  provider: null,
  provider_display_name: null,
  logged_in: false,
  email: null,
  device: null,
  last_sync_at: null,
  capabilities: [],
};

function friendlyLoginError(err: unknown): string {
  // STRIDE 数据面错误体为 {error}/{detail}/{code}；Go watch/login 失败用 `error`
  // 返回可读文案，ApiError 会把它存进 `.code`。优先展示，避免裸 "status 400"。
  if (err instanceof ApiError) {
    if (err.code) return err.code;
    if (err.detail) return err.detail;
  }
  return '登录失败，请检查账号密码';
}

Page<WatchPageData, WatchPageHandlers>({
  onShareAppMessage: defaultShareAppMessage,
  onShareTimeline: defaultShareTimeline,
  data: {
    statusBarHeight: 0,
    canBack: false,
    contentPaddingTop: 232,
    loading: true,
    watch: EMPTY_WATCH,
    lastSyncText: '—',
    historicalAnalysisText: '',
    syncStatusText: '',
    syncStages: [],
    syncDetailsOpen: false,
    syncCanRetry: false,
    syncRetrying: false,
    syncRetryError: '',
    connected: false,
    error: '',
    success: '',
    connectProvider: null,
    email: '',
    password: '',
    region: 'cn',
    regionIndex: 0,
    regionOptions: REGION_OPTIONS,
    connecting: false,
    disconnecting: false,
    showDisconnectConfirm: false,
  },

  onLoad(query: Record<string, string | undefined>) {
    this.setData({
      statusBarHeight: statusBarHeight(),
      canBack: getCurrentPages().length > 1,
      contentPaddingTop: contentPaddingTopRpx(),
    });
    // 绑定成功后的回跳目标（issue #864）：来源页（如抽奖活动页）把自己的完整
    // path+query encodeURIComponent 后经 redirect 传入；经 sanitizeRedirect 校验，
    // 空串 = 无回跳（既有入口），绑定成功后维持原状跳 onboarding。
    this._redirect = sanitizeRedirect(query.redirect);
    // 从 onboarding 引导页带 provider 进来：用户已经选过品牌了，直接进登录表单，
    // 不再让他对着 provider-grid 选第二遍。
    const provider = query.provider;
    if (provider === 'coros' || provider === 'garmin') {
      this.setData({ connectProvider: provider });
    }
  },

  onShow() {
    this.setData({ syncCanRetry: false, syncRetrying: false, syncRetryError: '' });
    void this.fetchWatch();
    this.stopHistoricalAnalysisPoll();
    void this.pollHistoricalAnalysis(this._historicalGeneration ?? 0);
  },

  onHide() {
    this.stopHistoricalAnalysisPoll();
  },

  onUnload() {
    this.stopHistoricalAnalysisPoll();
  },

  stopHistoricalAnalysisPoll() {
    this._historicalGeneration = (this._historicalGeneration ?? 0) + 1;
    if (this._historicalTimer !== undefined) clearTimeout(this._historicalTimer);
  },

  async pollHistoricalAnalysis(generation) {
    try {
      const view = await getOnboardingSyncSession();
      if (generation !== this._historicalGeneration) return;
      this.applySyncView(view, generation);
      return;
    } catch (err) {
      if (generation !== this._historicalGeneration) return;
      if (isNoSession(err) || isOnboardingSyncDisabled(err)) {
        this.setData({ historicalAnalysisText: '', syncStatusText: '', syncStages: [], syncCanRetry: false, syncRetryError: '' });
        return;
      }
    }
    this._historicalTimer = setTimeout(() => void this.pollHistoricalAnalysis(generation), SESSION_POLL_MS);
  },

  applySyncView(view, generation) {
    const sync = view.state === 'superseded' ? null : toSyncStatusViewModel(view);
    const canRetry = canRetryOnboardingSync(view);
    this.setData({
      historicalAnalysisText: historicalAnalysisLabel(view),
      syncStatusText: sync?.stateText ?? '',
      syncStages: sync?.stages ?? [],
      syncCanRetry: canRetry,
      syncRetryError: canRetry ? this.data.syncRetryError : '',
    });
    if (!isSessionTerminal(view.state) || view.historical_analysis_poll) {
      this._historicalTimer = setTimeout(() => void this.pollHistoricalAnalysis(generation), SESSION_POLL_MS);
    }
  },

  async onRetrySync() {
    const { connected, disconnecting, syncCanRetry, syncRetrying } = this.data;
    if (!connected || disconnecting || !syncCanRetry || syncRetrying) return;

    this.stopHistoricalAnalysisPoll();
    const generation = this._historicalGeneration ?? 0;
    this.setData({ syncRetrying: true, syncRetryError: '' });
    try {
      const view = await retryOnboardingSyncSession();
      if (generation !== this._historicalGeneration) return;

      this.applySyncView(view, generation);
      if (canRetryOnboardingSync(view)) {
        this.setData({ syncRetryError: '同步任务仍显示失败，请稍后重试' });
      }
    } catch {
      if (generation !== this._historicalGeneration) return;

      this.setData({ syncRetryError: '暂时无法确认是否开始重试，请稍后再试' });
      this._historicalTimer = setTimeout(() => void this.pollHistoricalAnalysis(generation), SESSION_POLL_MS);
    } finally {
      if (generation === this._historicalGeneration) this.setData({ syncRetrying: false });
    }
  },

  toggleSyncDetails() {
    this.setData({ syncDetailsOpen: !this.data.syncDetailsOpen });
  },

  async fetchWatch() {
    this.setData({ loading: true, error: '' });
    try {
      const info = await getWatchInfo();
      this.setData({
        watch: info,
        lastSyncText: fmtShanghaiMdHm(info.last_sync_at),
        connected: info.logged_in,
        loading: false,
      });
    } catch {
      this.setData({ loading: false, error: '加载手表信息失败' });
    }
  },

  onBack() {
    wx.navigateBack({ fail: () => wx.switchTab({ url: '/pages/coach/coach' }) });
  },

  onSelectProvider(e: WechatMiniprogram.TouchEvent) {
    const provider = e.currentTarget.dataset.provider as WatchProvider;
    if (!provider) return;
    this.setData({ connectProvider: provider, error: '' });
  },

  onBackToProviders() {
    this.setData({ connectProvider: null, error: '' });
  },

  onEmailInput(e: WechatMiniprogram.Input) {
    this.setData({ email: e.detail.value, error: '' });
  },

  onPasswordInput(e: WechatMiniprogram.Input) {
    this.setData({ password: e.detail.value, error: '' });
  },

  onRegionChange(e: { detail: { value: number } }) {
    const index = Number(e.detail.value) || 0;
    this.setData({ regionIndex: index, region: index === 1 ? 'global' : 'cn' });
  },

  async onConnect() {
    const { connectProvider, email, password, region, connecting } = this.data;
    if (connecting || !connectProvider || !email.trim() || !password.trim()) return;

    this.setData({ connecting: true, error: '' });
    try {
      await watchLogin(connectProvider, email.trim(), password, region);
      this.setData({
        success: '绑定成功',
        connectProvider: null,
        email: '',
        password: '',
        connecting: false,
      });
      wx.showToast({ title: '绑定成功', icon: 'success' });
      await this.fetchWatch();
      const userId = userStore.getState().user?.id;
      if (userId) {
        void triggerSyncAfterBind().catch((err) => {
          console.warn('[onboarding] 绑表后触发同步失败（同步页会重试）:', err);
        });
        // 带 redirect 进来（issue #864）：绑定成功回来源页（如抽奖活动页），
        // reLaunch 与登录/onboarding 的回跳方式一致（tab 页也能落）；
        // 不带则维持既有行为 —— redirectTo 去 onboarding 看同步进度。
        if (this._redirect) {
          wx.reLaunch({ url: this._redirect });
        } else {
          wx.redirectTo({ url: '/pages/onboarding/onboarding' });
        }
        // 已经跳走了，绑定成功横幅不用再清，也就不会在已卸载的页面上 setData。
        return;
      }
      setTimeout(() => this.setData({ success: '' }), 3000);
    } catch (err) {
      this.setData({ connecting: false, error: friendlyLoginError(err) });
    }
  },

  onDisconnectTap() {
    this.setData({ showDisconnectConfirm: true });
  },

  onCancelDisconnect() {
    this.setData({ showDisconnectConfirm: false });
  },

  async onConfirmDisconnect() {
    if (this.data.disconnecting) return;
    this.setData({ disconnecting: true, error: '' });
    try {
      await disconnectWatch();
      this.setData({ success: '已解除绑定', showDisconnectConfirm: false, disconnecting: false });
      wx.showToast({ title: '已解除绑定', icon: 'success' });
      await this.fetchWatch();
      setTimeout(() => this.setData({ success: '' }), 3000);
    } catch {
      this.setData({ disconnecting: false, error: '解除绑定失败，请重试' });
    }
  },
});
