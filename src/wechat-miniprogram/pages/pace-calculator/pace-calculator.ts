import {
  createPaceFavorite, deletePaceFavorite, fetchPaceFavorites, fetchPaceRaceTemplates,
  type PaceFavorite, type PaceFavoriteInput, type PaceRaceTemplate,
} from '../../services/pace-calculator';
import {
  applyRaceTemplate, calculate, decodeCalculation, encodeCalculation, HALF_MARATHON_KM,
  MARATHON_KM, MAX_SEGMENTS, type Calculation, type PaceResult, type PaceSegment, type QuickMode,
} from '../../utils/paceCalculator';
import { BUILTIN_PACE_RACE_TEMPLATES } from '../../services/pace-race-templates-data';
import { shanghaiDateFromIso } from '../../utils/date';
import { renderPaceCard } from '../../utils/paceCard';
import { saveImageToAlbum } from '../../utils/saveImage';
import { ApiError, requestSessionVersion } from '../../services/request';
import { userStore } from '../../store/user';

const PAGE = '/pages/pace-calculator/pace-calculator';
const LEGACY_FAVORITES_KEY = 'stride.pace-calculator.favorites.v1';
const CARD_REFRESH_DELAY_MS = 250;

function toast(title: string) {
  wx.showToast({ title, icon: 'none' });
}

interface LegacyFavorite extends PaceFavoriteInput {
  id: string;
}

interface FavoriteSession {
  userId: string;
  version: number;
}

type FavoriteRow = PaceFavorite & { summary: string; date: string; splits: PaceResult['checkpoints'] };
type SegmentRow = PaceSegment & { id: number };
type SplitView = 'rows' | 'checkpoints' | 'kilometers';
type InputEvent = WechatMiniprogram.CustomEvent<{ value: string }>;

interface PageData {
  tab: 'segment' | 'quick';
  modes: { key: string; label: string }[];
  quickMode: QuickMode;
  presets: { label: string; km: string }[];
  distance: string;
  time: string;
  pace: string;
  segments: SegmentRow[];
  maxSegments: number;
  templates: PaceRaceTemplate[];
  templateIndex: number;
  templateOptions: string[];
  selectedTemplate: PaceRaceTemplate | null;
  templatesLoading: boolean;
  templatesError: boolean;
  targetTime: string;
  targetPresets: string[];
  result: PaceResult | null;
  calculation: Calculation | null;
  splitView: SplitView;
  error: string;
  favorites: FavoriteRow[];
  favoritesSignedIn: boolean;
  favoritesLoading: boolean;
  favoritesError: boolean;
  favoritesBusy: boolean;
  legacyFavoritesCount: number;
  legacyImportMessage: string;
  showFavorites: boolean;
  expandedFavoriteId: string;
  showCard: boolean;
  cardTitle: string;
  cardMessage: string;
  cardImage: string;
  cardBusy: boolean;
  cardFailed: boolean;
}

let loginCalculationDraft: Calculation | null = null;

function favoriteRows(favorites: PaceFavorite[]): FavoriteRow[] {
  return favorites.flatMap((favorite) => {
    const calculated = calculate(favorite.calculation);
    if ('error' in calculated) return [];
    const { distance, time, pace } = calculated.result;
    const date = shanghaiDateFromIso(favorite.created_at);
    return [{ ...favorite, summary: `${distance} · ${time} · ${pace}`, date, splits: calculated.result.checkpoints }];
  });
}

function readLegacyFavorites(): LegacyFavorite[] {
  const entries = wx.getStorageSync<LegacyFavorite[]>(LEGACY_FAVORITES_KEY);
  return Array.isArray(entries) ? entries : [];
}

function showFavoriteModal(options: WechatMiniprogram.ShowModalOption): Promise<WechatMiniprogram.ShowModalSuccessCallbackResult> {
  return new Promise((resolve, reject) => wx.showModal({ ...options, success: resolve, fail: reject }));
}

let nextSegmentId = 0;

function segmentRows(segments: PaceSegment[]): SegmentRow[] {
  return segments.map(({ end, pace, note, terrain }) => ({
    id: nextSegmentId++, end, pace, note: note || '', terrain: terrain || '',
  }));
}

function templateOptions(templates: PaceRaceTemplate[]): string[] {
  return ['请选择赛事', ...templates.map(({ name }) => name)];
}

function cleanSegments(): PaceSegment[] {
  return [{ end: '5', pace: '5:00' }, { end: '', pace: '5:00' }];
}

function presetSegments(distance: number): PaceSegment[] {
  const points = [5, 10, 15, 20, 25, 30, 35, 40].filter((point) => point < distance);
  return [...points, distance].map((end) => ({ end: String(end), pace: '5:00' }));
}

const initialPageData: PageData = {
  tab: 'segment',
  modes: [{ key: 'pace', label: '求配速' }, { key: 'time', label: '求用时' }, { key: 'distance', label: '求距离' }],
  quickMode: 'pace',
  presets: [
    { label: '全马', km: '42.195' }, { label: '半马', km: '21.0975' }, { label: '10K', km: '10' },
    { label: '5K', km: '5' }, { label: '1 英里', km: '1.609344' }, { label: '800 米', km: '0.8' },
  ],
  distance: String(MARATHON_KM),
  time: '3:30:00',
  pace: '5:00',
  segments: segmentRows(cleanSegments()),
  maxSegments: MAX_SEGMENTS,
  templates: BUILTIN_PACE_RACE_TEMPLATES,
  templateIndex: 0,
  templateOptions: templateOptions(BUILTIN_PACE_RACE_TEMPLATES),
  selectedTemplate: null,
  templatesLoading: false,
  templatesError: false,
  targetTime: '3:30:00',
  targetPresets: ['3:00:00', '3:30:00', '4:00:00', '4:30:00', '5:00:00'],
  result: null,
  calculation: null,
  splitView: 'rows',
  error: '',
  favorites: [],
  favoritesSignedIn: false,
  favoritesLoading: false,
  favoritesError: false,
  favoritesBusy: false,
  legacyFavoritesCount: 0,
  legacyImportMessage: '',
  showFavorites: false,
  expandedFavoriteId: '',
  showCard: false,
  cardTitle: '',
  cardMessage: '',
  cardImage: '',
  cardBusy: false,
  cardFailed: false,
};

Page({
  data: initialPageData,

  cardRefreshTimer: undefined as ReturnType<typeof setTimeout> | undefined,
  cardRendering: false,
  cardRevision: 0 as number | null,

  favoriteSession: null as FavoriteSession | null,
  unsubscribeFavorites: undefined as (() => void) | undefined,
  favoritesVisible: false,
  favoriteRefreshPending: false,
  favoriteRecoveryAttempted: false,
  loadedFavoriteUserId: '',

  onLoad(options) {
    this.unsubscribeFavorites = userStore.subscribe(() => this.syncFavoriteSession());
    const draft = options.favoriteDraft === '1' ? loginCalculationDraft : null;
    loginCalculationDraft = null;
    if (draft) {
      this.restoreCalculation(draft);
    } else if (options.share) {
      const shared = decodeCalculation(options.share);
      if (!shared || !this.restoreCalculation(shared)) {
        this.setData({ error: '分享的方案无法打开，可以重新计算' });
      }
    }
    void this.loadTemplates();
  },

  onShow() {
    this.favoritesVisible = true;
    this.syncFavoriteSession(true);
  },

  onHide() {
    this.favoritesVisible = false;
  },

  onReady() {
    if (this.data.result) this.scrollToResult();
  },

  onUnload() {
    this.unsubscribeFavorites?.();
    this.favoriteSession = null;
    this.favoritesVisible = false;
    this.clearCardRefresh();
    this.cardRevision = null;
  },

  scrollToResult() {
    wx.nextTick(() => wx.pageScrollTo({ selector: '#pace-result', duration: 200 }));
  },

  async loadTemplates() {
    if (this.data.templatesLoading) return;
    this.setData({ templatesLoading: true, templatesError: false });
    try {
      const templates = await fetchPaceRaceTemplates();
      const templateIndex = templates.findIndex(({ key }) => key === this.data.selectedTemplate?.key) + 1;
      this.setData({
        templates,
        templateOptions: templateOptions(templates),
        templateIndex,
        selectedTemplate: templates[templateIndex - 1] ?? null,
      });
    } catch {
      this.setData({ templatesError: true });
    } finally {
      this.setData({ templatesLoading: false });
    }
  },

  onTabTap(e: WechatMiniprogram.TouchEvent) {
    const tab = e.currentTarget.dataset.tab as 'segment' | 'quick';
    if (tab !== this.data.tab) this.setData({ tab, result: null, calculation: null, error: '' });
  },

  onQuickModeTap(e: WechatMiniprogram.TouchEvent) {
    const quickMode = e.currentTarget.dataset.mode as QuickMode;
    if (quickMode !== this.data.quickMode) this.setData({ quickMode, result: null, calculation: null, error: '' });
  },

  onInput(e: InputEvent) {
    const field = e.currentTarget.dataset.field as 'distance' | 'time' | 'pace' | 'targetTime';
    if (field === 'targetTime') {
      this.setData({ targetTime: e.detail.value, error: '' });
      return;
    }
    this.setData({ [field]: e.detail.value, result: null, calculation: null, error: '' });
  },

  onDistanceTap(e: WechatMiniprogram.TouchEvent) {
    this.setData({ distance: e.currentTarget.dataset.km as string, result: null, calculation: null, error: '' });
  },

  onTemplateChange(e: InputEvent) {
    const templateIndex = Number(e.detail.value);
    this.setData({ templateIndex, selectedTemplate: this.data.templates[templateIndex - 1] ?? null, error: '' });
  },

  onTargetTap(e: WechatMiniprogram.TouchEvent) {
    this.setData({ targetTime: e.currentTarget.dataset.time as string, error: '' });
  },

  onApplyTemplate() {
    const { selectedTemplate, targetTime } = this.data;
    if (!selectedTemplate) {
      this.setData({ error: '请先选择赛事模板' });
      return;
    }
    const segments = applyRaceTemplate(selectedTemplate, targetTime);
    if (!segments) {
      this.setData({ error: '请输入 2 至 8 小时的目标用时，例如 3:30:00' });
      return;
    }
    this.updateSegments(segmentRows(segments));
    toast('已填充分段，可以调整后计算');
  },

  updateSegments(segments: SegmentRow[]) {
    this.setData({ segments, result: null, calculation: null, error: '' });
  },

  onFillSegments(e: WechatMiniprogram.TouchEvent) {
    const type = e.currentTarget.dataset.type;
    const segments = type === 'reset'
      ? cleanSegments()
      : presetSegments(type === 'full' ? MARATHON_KM : HALF_MARATHON_KM);
    this.updateSegments(segmentRows(segments));
  },

  onSegmentInput(e: InputEvent) {
    const { index, field } = e.currentTarget.dataset as { index: number; field: 'end' | 'pace' };
    const value = e.detail.value;
    const current = this.data.segments[index];
    if (!current || current[field] === value) return;
    const segments = this.data.segments.map((segment, i) => {
      const updated = i === index ? { ...segment, [field]: value } : segment;
      // Changing an endpoint also moves the start of the following segment.
      return field === 'end' && (i === index || i === index + 1)
        ? { ...updated, note: '', terrain: '' }
        : updated;
    });
    this.updateSegments(segments);
  },

  onAddSegment() {
    if (this.data.segments.length >= MAX_SEGMENTS) return;
    const last = this.data.segments[this.data.segments.length - 1];
    this.updateSegments([...this.data.segments, ...segmentRows([{ end: '', pace: last.pace }])]);
  },

  onRemoveSegment(e: WechatMiniprogram.TouchEvent) {
    if (this.data.segments.length <= 1) return;
    const index = Number(e.currentTarget.dataset.index);
    const segments = this.data.segments
      .filter((_, i) => i !== index)
      .map((segment, i) => i === index ? { ...segment, note: '', terrain: '' } : segment);
    this.updateSegments(segments);
  },

  onCalculate() {
    const { tab, quickMode, segments, distance, time, pace } = this.data;
    if (this.restoreCalculation(tab === 'segment'
      ? { mode: 'segment', segments }
      : { mode: quickMode, distance, time, pace }, true)) {
      this.scrollToResult();
    }
  },

  restoreCalculation(calculation: Calculation, keepSegmentIds = false): boolean {
    const calculated = calculate(calculation);
    if ('error' in calculated) {
      this.setData({ result: null, calculation: null, error: calculated.error });
      return false;
    }
    if (calculation.mode === 'segment') {
      this.setData({ tab: 'segment', segments: keepSegmentIds ? this.data.segments : segmentRows(calculation.segments), splitView: 'rows' });
    } else {
      this.setData({
        tab: 'quick', quickMode: calculation.mode, splitView: 'checkpoints',
        distance: calculation.distance || this.data.distance,
        time: calculation.time || this.data.time,
        pace: calculation.pace || this.data.pace,
      });
    }
    this.setData({ result: calculated.result, calculation, error: '' });
    return true;
  },

  onSplitTap(e: WechatMiniprogram.TouchEvent) {
    this.setData({ splitView: e.currentTarget.dataset.split as SplitView });
  },

  syncFavoriteSession(refresh = false) {
    const active = userStore.getAuthenticatedSession();
    const userId = active?.userId;
    const session = this.favoriteSession;
    if (active && session?.userId === userId && session.version === active.version) {
      if (refresh) void this.refreshFavorites();
      return;
    }

    if (!userId && !session) return;

    if (this.loadedFavoriteUserId && this.loadedFavoriteUserId !== userId) {
      this.loadedFavoriteUserId = '';
      this.clearCardRefresh();
      if (this.cardRevision !== null) this.cardRevision++;
      this.setData({
        segments: segmentRows(cleanSegments()), selectedTemplate: null, templateIndex: 0,
        distance: String(MARATHON_KM), time: '3:30:00', pace: '5:00',
        result: null, calculation: null, showCard: false, cardImage: '', error: '',
      });
    }
    this.favoriteSession = active;
    this.favoriteRefreshPending = false;
    this.setData({
      favorites: [], favoritesSignedIn: !!userId, favoritesLoading: false, favoritesError: false,
      favoritesBusy: false, legacyFavoritesCount: 0, legacyImportMessage: '', expandedFavoriteId: '',
    });
    if (this.favoritesVisible && userId) void this.refreshFavorites();
  },

  isFavoriteSessionCurrent(session: FavoriteSession): boolean {
    return this.favoriteSession === session && session.version === requestSessionVersion;
  },

  handleFavoriteAuthFailure(error: unknown, status?: string): boolean {
    if (!(error instanceof ApiError) || error.statusCode !== 401) return false;
    userStore.clear();
    if (status) toast(status);
    if (this.favoriteRecoveryAttempted) {
      if (!status) toast('请登录后使用收藏');
      return true;
    }
    this.favoriteRecoveryAttempted = true;
    const notify = () => {
      if (this.favoritesVisible && !this.favoriteSession && !status) toast('请登录后使用收藏');
    };
    const recovery = getApp<IAppOption>()?.recoverSession?.();
    if (recovery) {
      void recovery.then((restored) => { if (!restored) notify(); }, notify);
    } else {
      notify();
    }
    return true;
  },

  finishFavoriteRequest(session: FavoriteSession, field: 'favoritesLoading' | 'favoritesBusy') {
    if (!this.isFavoriteSessionCurrent(session)) return;
    this.setData({ [field]: false });
    if (this.favoriteRefreshPending && this.favoritesVisible) void this.refreshFavorites();
  },

  onRetryFavorites() {
    void this.refreshFavorites();
  },

  async refreshFavorites() {
    const session = this.favoriteSession;
    if (!session || !this.isFavoriteSessionCurrent(session)) return;
    if (this.data.favoritesLoading || this.data.favoritesBusy) {
      this.favoriteRefreshPending = true;
      return;
    }
    this.favoriteRefreshPending = false;
    this.setData({ favoritesLoading: true, favoritesError: false });
    try {
      this.setData({ legacyFavoritesCount: readLegacyFavorites().length });
    } catch {
      this.setData({ legacyImportMessage: '读取本机收藏失败，请重新打开收藏后重试。' });
    }
    try {
      const favorites = await fetchPaceFavorites();
      if (!this.isFavoriteSessionCurrent(session)) return;
      const rows = favoriteRows(favorites);
      this.setData({
        favorites: rows,
        expandedFavoriteId: rows.some(({ id }) => id === this.data.expandedFavoriteId) ? this.data.expandedFavoriteId : '',
      });
    } catch (error) {
      if (this.isFavoriteSessionCurrent(session) && !this.handleFavoriteAuthFailure(error)) {
        this.setData({ favoritesError: true });
      }
    } finally {
      this.finishFavoriteRequest(session, 'favoritesLoading');
    }
  },

  onToggleFavorites() {
    const showFavorites = !this.data.showFavorites;
    this.setData({ showFavorites });
    if (showFavorites) this.syncFavoriteSession(true);
  },

  onToggleFavoriteDetails(e: WechatMiniprogram.TouchEvent) {
    const id = e.currentTarget.dataset.id as string;
    this.setData({ expandedFavoriteId: this.data.expandedFavoriteId === id ? '' : id });
  },

  onFavoriteLogin() {
    if (!this.favoritesVisible || this.favoriteSession) return;
    const { calculation } = this.data;
    loginCalculationDraft = calculation;
    const target = calculation ? `${PAGE}?favoriteDraft=1` : PAGE;
    wx.navigateTo({ url: `/pages/login/login?redirect=${encodeURIComponent(target)}` });
  },

  rememberFavorite(favorite: PaceFavorite) {
    if (this.data.favorites.some(({ id }) => id === favorite.id)) return;
    const favorites = [...this.data.favorites, ...favoriteRows([favorite])];
    favorites.sort((a, b) =>
      Date.parse(b.created_at) - Date.parse(a.created_at) || b.id.length - a.id.length || b.id.localeCompare(a.id));
    this.setData({ favorites });
  },

  async onSaveFavorite() {
    const { calculation, result, favoritesBusy, favoritesLoading } = this.data;
    if (!calculation || !result || favoritesBusy || favoritesLoading) return;
    const session = this.favoriteSession;
    if (!session || !this.isFavoriteSessionCurrent(session)) {
      const { isLoading, sessionVersion } = userStore.getState();
      if (isLoading || sessionVersion !== requestSessionVersion) {
        toast('正在检查登录状态，请稍后');
        return;
      }
      const { confirm } = await showFavoriteModal({
        title: '登录后收藏', content: '登录砺跑账号后，可以在其他设备上查看收藏。', confirmText: '去登录',
      }).catch(() => ({ confirm: false }));
      if (confirm) this.onFavoriteLogin();
      return;
    }

    this.setData({ favoritesBusy: true });
    try {
      const defaultName = `${result.distance} · ${result.time}`;
      const { confirm, content } = await showFavoriteModal({
        title: '收藏配速方案', editable: true, placeholderText: defaultName, confirmText: '收藏',
      });
      if (!confirm || !this.isFavoriteSessionCurrent(session)) return;
      const name = Array.from(content?.trim() || defaultName).slice(0, 24).join('');
      const saved = await createPaceFavorite({ name, calculation });
      if (!this.isFavoriteSessionCurrent(session)) return;
      this.rememberFavorite(saved);
      this.setData({ showFavorites: true });
    } catch (error) {
      if (!this.isFavoriteSessionCurrent(session) || this.handleFavoriteAuthFailure(error)) return;
      const full = error instanceof ApiError && error.code === 'pace_favorite_limit';
      toast(full ? '最多收藏 20 个方案，请先删除旧方案' : '保存收藏失败，请重试');
    } finally {
      this.finishFavoriteRequest(session, 'favoritesBusy');
    }
  },

  onLoadFavorite(e: WechatMiniprogram.TouchEvent) {
    const session = this.favoriteSession;
    if (!session || !this.isFavoriteSessionCurrent(session)) return;
    const favorite = this.data.favorites.find(({ id }) => id === e.currentTarget.dataset.id);
    if (favorite && this.restoreCalculation(favorite.calculation)) {
      this.loadedFavoriteUserId = session.userId;
      this.scrollToResult();
    }
  },

  async onDeleteFavorite(e: WechatMiniprogram.TouchEvent) {
    const session = this.favoriteSession;
    if (!session || !this.isFavoriteSessionCurrent(session) || this.data.favoritesBusy || this.data.favoritesLoading) return;
    const id = e.currentTarget.dataset.id as string;
    this.setData({ favoritesBusy: true });
    try {
      const { confirm } = await showFavoriteModal({ title: '删除这个收藏？', confirmText: '删除' });
      if (!confirm || !this.isFavoriteSessionCurrent(session)) return;
      await deletePaceFavorite(id);
      if (!this.isFavoriteSessionCurrent(session)) return;
      this.setData({
        favorites: this.data.favorites.filter((favorite) => favorite.id !== id),
        expandedFavoriteId: this.data.expandedFavoriteId === id ? '' : this.data.expandedFavoriteId,
      });
    } catch (error) {
      if (this.isFavoriteSessionCurrent(session) && !this.handleFavoriteAuthFailure(error)) {
        toast('删除收藏失败，请重试');
      }
    } finally {
      this.finishFavoriteRequest(session, 'favoritesBusy');
    }
  },

  async onImportLegacyFavorites() {
    const session = this.favoriteSession;
    if (!session || !this.isFavoriteSessionCurrent(session) || this.data.favoritesBusy || this.data.favoritesLoading) return;
    this.setData({ favoritesBusy: true });
    try {
      const entries = readLegacyFavorites();
      if (!entries.length) {
        this.setData({ legacyFavoritesCount: 0 });
        return;
      }
      const { confirm } = await showFavoriteModal({
        title: '导入本机收藏', content: `将本机的 ${entries.length} 条配速收藏导入当前登录账号？`, confirmText: '导入',
      });
      if (!confirm || !this.isFavoriteSessionCurrent(session)) return;
      this.setData({ legacyImportMessage: '' });
      await this.importLegacyFavorites(session, entries);
    } catch {
      if (this.isFavoriteSessionCurrent(session)) {
        this.setData({ legacyImportMessage: '无法读取本机收藏，请重试。' });
      }
    } finally {
      this.finishFavoriteRequest(session, 'favoritesBusy');
    }
  },

  async importLegacyFavorites(session: FavoriteSession, entries: LegacyFavorite[]) {
    let confirmed = 0;
    let message = '';
    for (const entry of entries) {
      if (!this.isFavoriteSessionCurrent(session)) return;
      let saved: PaceFavorite;
      try {
        saved = await createPaceFavorite(entry);
      } catch (error) {
        if (!this.isFavoriteSessionCurrent(session)) return;
        if (error instanceof ApiError && error.statusCode === 401) {
          this.handleFavoriteAuthFailure(error, `已确认 ${confirmed} 条，剩余 ${this.data.legacyFavoritesCount} 条。登录后可继续导入。`);
          return;
        }
        if (error instanceof ApiError && error.code === 'pace_favorite_limit') {
          message = '云端收藏已满，腾出名额后可继续导入。';
          continue;
        }
        if (error instanceof ApiError && (error.statusCode === 400 || error.statusCode === 422)) {
          message ||= '有收藏未通过校验，已保留在本机。';
          continue;
        }
        message = '导入中断，请重试。';
        break;
      }
      if (!this.isFavoriteSessionCurrent(session)) return;
      this.rememberFavorite(saved);
      try {
        const pending = readLegacyFavorites();
        const index = pending.findIndex((item) =>
          item?.id === entry.id && item.name === entry.name
          && JSON.stringify(item.calculation) === JSON.stringify(entry.calculation));
        if (index >= 0) pending.splice(index, 1);
        wx.setStorageSync(LEGACY_FAVORITES_KEY, pending);
        confirmed++;
        this.setData({ legacyFavoritesCount: pending.length });
      } catch {
        message = '云端已保存，本机记录未能清理。重试不会重复收藏。';
        break;
      }
    }
    const remaining = this.data.legacyFavoritesCount;
    this.setData({
      legacyImportMessage: `已确认 ${confirmed} 条，剩余 ${remaining} 条。${message}`,
      showFavorites: true,
    });
  },

  onOpenCard() {
    if (this.cardRevision === null || !this.data.result) return;
    this.cardRevision++;
    this.setData({ showCard: true, cardImage: '', cardTitle: '', cardMessage: '', cardBusy: true, cardFailed: false });
    void this.refreshCard();
  },

  onCloseCard() {
    this.clearCardRefresh();
    this.setData({ showCard: false });
  },

  onCardInput(e: InputEvent) {
    const field = e.currentTarget.dataset.field as 'cardTitle' | 'cardMessage';
    if (this.cardRevision === null || !this.data.showCard || e.detail.value === this.data[field]) return;
    this.cardRevision++;
    this.setData({ [field]: e.detail.value, cardBusy: true, cardFailed: false });
    this.clearCardRefresh();
    this.cardRefreshTimer = setTimeout(() => {
      this.cardRefreshTimer = undefined;
      void this.refreshCard();
    }, CARD_REFRESH_DELAY_MS);
  },

  clearCardRefresh() {
    clearTimeout(this.cardRefreshTimer);
    this.cardRefreshTimer = undefined;
  },

  async refreshCard() {
    const { result, showCard, cardTitle, cardMessage } = this.data;
    const revision = this.cardRevision;
    if (!result || !showCard || revision === null || this.cardRendering) return;
    this.cardRendering = true;
    this.setData({ cardBusy: true, cardFailed: false });
    let image = '';
    try {
      image = await renderPaceCard(result, cardTitle.trim(), cardMessage.trim());
    } catch {
      // Keep the previous preview visible. Saving can retry the current text.
    } finally {
      this.cardRendering = false;
    }
    if (this.cardRevision === null || !this.data.showCard) return;
    // All renders share one canvas. Drop stale results and service the latest edit.
    if (revision !== this.cardRevision) {
      if (this.cardRefreshTimer === undefined) void this.refreshCard();
      return;
    }
    this.setData({ cardBusy: false, cardFailed: !image, cardImage: image || this.data.cardImage });
  },

  async onSaveCard() {
    if (this.data.cardBusy) return;
    if (this.data.cardFailed) await this.refreshCard();
    const { showCard, cardBusy, cardFailed, cardImage } = this.data;
    if (this.cardRevision === null || !showCard || cardBusy || cardFailed || !cardImage) return;
    const status = await saveImageToAlbum(cardImage);
    if (status === 'saved') toast('已保存到相册');
    if (status === 'failed') toast('保存失败，请重试');
  },

  onShareAppMessage() {
    const { calculation, result } = this.data;
    return calculation && result
      ? { title: `配速方案 · ${result.distance} · ${result.time}`, path: `${PAGE}?share=${encodeCalculation(calculation)}` }
      : { title: '砺跑 · 配速计算器', path: PAGE };
  },
});
