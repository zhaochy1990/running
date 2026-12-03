import {
  calculate, decodeCalculation, encodeCalculation, HALF_MARATHON_KM,
  MARATHON_KM, MAX_SEGMENTS, type Calculation, type PaceResult, type PaceSegment, type QuickMode,
} from '../../utils/paceCalculator';
import { getPlanSessions, pushCustomWorkout, upsertCustomWorkout } from '../../services/plan';
import { randomRequestId } from '../../services/plan-jobs';
import { getWatchInfo } from '../../services/watch';
import { userStore } from '../../store/user';
import { openLogin } from '../../utils/authGate';
import { shanghaiDateFromIso, shanghaiToday } from '../../utils/date';
import { friendlyApiError } from '../../utils/friendlyError';
import { renderPaceCard } from '../../utils/paceCard';
import { buildPaceWorkout, workoutPaceRanges, type WorkoutPaceRange } from '../../utils/pace-workout';
import { saveImageToAlbum } from '../../utils/saveImage';

const PAGE = '/pages/pace-calculator/pace-calculator';
const FAVORITES_KEY = 'stride.pace-calculator.favorites.v1';
const CALENDAR_DRAFT_KEY = 'stride.pace-calculator.calendar-draft.v1';
const MAX_FAVORITES = 20;
const CARD_REFRESH_DELAY_MS = 250;

function toast(title: string) {
  wx.showToast({ title, icon: 'none' });
}

interface Favorite {
  id: string;
  name: string;
  calculation: Calculation;
}

type FavoriteRow = Favorite & { summary: string; date: string; splits: PaceResult['checkpoints'] };
type SegmentRow = PaceSegment & { id: number };
type SplitView = 'rows' | 'checkpoints' | 'kilometers';
type InputEvent = WechatMiniprogram.CustomEvent<{ value: string }>;

interface CalendarDraft {
  token: string;
  calculation: Calculation;
  date: string;
  ranges: WorkoutPaceRange[];
  savedWorkout?: { id: string; userId: string };
}

interface PaceCalculatorPageData {
  tab: 'segment' | 'quick';
  modes: Array<{ key: QuickMode; label: string }>;
  quickMode: QuickMode;
  presets: Array<{ label: string; km: string }>;
  distance: string;
  time: string;
  pace: string;
  segments: SegmentRow[];
  maxSegments: number;
  result: PaceResult | null;
  calculation: Calculation | null;
  splitView: SplitView;
  error: string;
  favorites: FavoriteRow[];
  showFavorites: boolean;
  expandedFavoriteId: string;
  showCard: boolean;
  cardTitle: string;
  cardMessage: string;
  cardImage: string;
  cardBusy: boolean;
  cardFailed: boolean;
  showCalendar: boolean;
  calendarDate: string;
  calendarRanges: WorkoutPaceRange[];
  calendarSaved: boolean;
  calendarPushed: boolean;
  calendarBusy: '' | 'save' | 'push';
  calendarError: string;
  calendarNeedsWatch: boolean;
}

function favoriteRows(favorites: Favorite[]): FavoriteRow[] {
  return favorites.flatMap((favorite) => {
    const calculated = calculate(favorite.calculation);
    if ('error' in calculated) return [];
    const { distance, time, pace } = calculated.result;
    const date = shanghaiDateFromIso(new Date(Number(favorite.id)).toISOString());
    return [{ ...favorite, summary: `${distance} · ${time} · ${pace}`, date, splits: calculated.result.checkpoints }];
  });
}

let nextSegmentId = 0;

function segmentRows(segments: PaceSegment[]): SegmentRow[] {
  return segments.map(({ end, pace, note, terrain }) => ({
    id: nextSegmentId++, end, pace, note: note || '', terrain: terrain || '',
  }));
}

function cleanSegments(): PaceSegment[] {
  return [{ end: '5', pace: '5:00' }, { end: '', pace: '5:00' }];
}

function presetSegments(distance: number): PaceSegment[] {
  const points = [5, 10, 15, 20, 25, 30, 35, 40].filter((point) => point < distance);
  return [...points, distance].map((end) => ({ end: String(end), pace: '5:00' }));
}

const initialData: PaceCalculatorPageData = {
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
  result: null,
  calculation: null,
  splitView: 'rows',
  error: '',
  favorites: [],
  showFavorites: false,
  expandedFavoriteId: '',
  showCard: false,
  cardTitle: '',
  cardMessage: '',
  cardImage: '',
  cardBusy: false,
  cardFailed: false,
  showCalendar: false,
  calendarDate: '',
  calendarRanges: [],
  calendarSaved: false,
  calendarPushed: false,
  calendarBusy: '',
  calendarError: '',
  calendarNeedsWatch: false,
};

Page({
  data: initialData,

  cardRefreshTimer: undefined as ReturnType<typeof setTimeout> | undefined,
  cardRendering: false,
  cardRevision: 0 as number | null,
  calendarSaveToken: '',
  calendarWorkoutId: '',
  calendarPushUncertain: false,

  onLoad(options) {
    try {
      const saved = wx.getStorageSync<Favorite[]>(FAVORITES_KEY);
      if (Array.isArray(saved)) this.setData({ favorites: favoriteRows(saved) });
    } catch {
      toast('读取收藏失败');
    }
    if (options.calendar && this.restoreCalendarDraft(options.calendar)) return;
    if (options.share) {
      const shared = decodeCalculation(options.share);
      if (!shared || !this.restoreCalculation(shared)) {
        this.setData({ error: '分享的方案无法打开，可以重新计算' });
      }
    }
  },

  onReady() {
    if (this.data.result) this.scrollToResult();
  },

  onUnload() {
    this.clearCardRefresh();
    this.cardRevision = null;
  },

  scrollToResult() {
    wx.nextTick(() => wx.pageScrollTo({ selector: '#pace-result', duration: 200 }));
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
    const field = e.currentTarget.dataset.field as 'distance' | 'time' | 'pace';
    this.setData({ [field]: e.detail.value, result: null, calculation: null, error: '' });
  },

  onDistanceTap(e: WechatMiniprogram.TouchEvent) {
    this.setData({ distance: e.currentTarget.dataset.km as string, result: null, calculation: null, error: '' });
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
    this.calendarSaveToken = '';
    this.calendarWorkoutId = '';
    this.calendarPushUncertain = false;
    this.setData({
      result: calculated.result, calculation, error: '',
      calendarSaved: false, calendarPushed: false,
    });
    return true;
  },

  onOpenCalendar() {
    const { result } = this.data;
    if (!result) return;
    if (!this.calendarSaveToken) {
      this.calendarSaveToken = randomRequestId('mp-pace');
      this.setData({
        calendarDate: shanghaiToday(),
        calendarRanges: workoutPaceRanges(result),
        calendarNeedsWatch: false,
        calendarError: '',
      });
    }
    this.setData({ showCalendar: true });
  },

  restoreCalendarDraft(token: string): boolean {
    try {
      const draft = wx.getStorageSync<CalendarDraft>(CALENDAR_DRAFT_KEY);
      if (draft?.token !== token) return false;
      if (draft.savedWorkout && draft.savedWorkout.userId !== userStore.getState().user?.id) return false;
      if (!this.restoreCalculation(draft.calculation)) return false;
      wx.removeStorageSync(CALENDAR_DRAFT_KEY);
      this.calendarSaveToken = draft.token;
      this.calendarWorkoutId = draft.savedWorkout?.id ?? '';
      this.setData({
        showCalendar: true, calendarDate: draft.date, calendarRanges: draft.ranges,
        calendarSaved: !!draft.savedWorkout,
      }, () => {
        if (draft.savedWorkout) void this.submitCalendar(true);
      });
      return true;
    } catch {
      toast('未能恢复训练课，请重新计算');
      return false;
    }
  },

  stashCalendarDraft(savedWorkout?: CalendarDraft['savedWorkout']): string | null {
    const { calculation, calendarDate, calendarRanges } = this.data;
    if (!calculation) return null;
    const draft: CalendarDraft = {
      token: this.calendarSaveToken, calculation, date: calendarDate, ranges: calendarRanges, savedWorkout,
    };
    try {
      wx.setStorageSync(CALENDAR_DRAFT_KEY, draft);
      return `${PAGE}?calendar=${draft.token}`;
    } catch {
      this.setData({ calendarError: '暂存训练课失败，请重试' });
      return null;
    }
  },

  onCloseCalendar() {
    if (!this.data.calendarBusy) this.setData({ showCalendar: false });
  },

  onCalendarDateChange(e: InputEvent) {
    if (this.data.calendarBusy || this.data.calendarSaved) return;
    this.setData({ calendarDate: e.detail.value, calendarError: '' });
  },

  onCalendarPaceInput(e: InputEvent) {
    if (this.data.calendarBusy || this.data.calendarSaved) return;
    const { index, bound } = e.currentTarget.dataset as { index: number; bound: 'fast' | 'slow' };
    this.setData({ [`calendarRanges[${index}].${bound}`]: e.detail.value, calendarError: '' });
  },

  onSaveCalendar() {
    return this.submitCalendar(false);
  },

  onPushCalendar() {
    return this.submitCalendar(true);
  },

  onBindCalendarWatch() {
    const userId = userStore.getState().user?.id;
    if (this.data.calendarBusy || !this.calendarWorkoutId || !userId) return;
    const redirect = this.stashCalendarDraft({ id: this.calendarWorkoutId, userId });
    if (redirect) wx.navigateTo({ url: `/pages/watch/watch?redirect=${encodeURIComponent(redirect)}` });
  },

  async submitCalendar(push: boolean) {
    const { showCalendar, calendarBusy, calendarSaved, calendarPushed, calendarRanges, calendarDate } = this.data;
    if (!showCalendar || calendarBusy || (push ? calendarPushed : calendarSaved)) return;

    const { isAuthenticated, user } = userStore.getState();
    if (!isAuthenticated || !user) {
      const redirect = this.stashCalendarDraft();
      if (redirect) openLogin(redirect);
      return;
    }
    this.setData({ calendarBusy: push ? 'push' : 'save', calendarError: '', calendarNeedsWatch: false });
    try {
      if (!this.calendarWorkoutId) {
        const draft = buildPaceWorkout(calendarRanges, calendarDate, this.calendarSaveToken);
        if ('error' in draft) {
          this.setData({ calendarError: draft.error });
          return;
        }
        const saved = await upsertCustomWorkout(draft.card);
        this.calendarWorkoutId = saved.workout_id;
        this.setData({ calendarSaved: true });
      }
      if (!push) {
        wx.showToast({ title: '已保存到训练日历', icon: 'success' });
        return;
      }
      const watch = await getWatchInfo();
      if (!watch.provider || !watch.logged_in) {
        this.setData({ calendarNeedsWatch: true, calendarError: '绑定手表后即可推送这节课' });
        return;
      }
      if (!watch.capabilities.includes('push_run_workout')) {
        this.setData({ calendarError: '当前手表账号不支持推送跑步课' });
        return;
      }
      await this.pushSavedCalendarWorkout(user.id, calendarDate);
    } catch (error) {
      const fallback = this.calendarWorkoutId ? '推送失败，请重试' : '保存失败，请重试';
      this.setData({ calendarError: friendlyApiError(error, fallback) });
    } finally {
      this.setData({ calendarBusy: '' });
    }
  },

  async isCalendarWorkoutPushed(userId: string, date: string, workoutId: string): Promise<boolean> {
    try {
      const { sessions } = await getPlanSessions(userId, date, date);
      return sessions.some((session) => session.workout_id === workoutId && session.pushed);
    } catch {
      return false;
    }
  },

  async pushSavedCalendarWorkout(userId: string, date: string) {
    const workoutId = this.calendarWorkoutId;
    if (!this.calendarPushUncertain || !(await this.isCalendarWorkoutPushed(userId, date, workoutId))) {
      this.calendarPushUncertain = true;
      try {
        await pushCustomWorkout(workoutId, date);
      } catch (error) {
        if (!(await this.isCalendarWorkoutPushed(userId, date, workoutId))) throw error;
      }
    }
    this.calendarPushUncertain = false;
    this.setData({ calendarPushed: true });
    wx.showToast({ title: '已推送到手表', icon: 'success' });
  },

  onSplitTap(e: WechatMiniprogram.TouchEvent) {
    this.setData({ splitView: e.currentTarget.dataset.split as SplitView });
  },

  onToggleFavorites() {
    this.setData({ showFavorites: !this.data.showFavorites });
  },

  onToggleFavoriteDetails(e: WechatMiniprogram.TouchEvent) {
    const id = e.currentTarget.dataset.id as string;
    this.setData({ expandedFavoriteId: this.data.expandedFavoriteId === id ? '' : id });
  },

  persistFavorites(favorites: Favorite[]) {
    try {
      const stored = favorites.map(({ id, name, calculation }) => ({ id, name, calculation }));
      wx.setStorageSync(FAVORITES_KEY, stored);
      this.setData({ favorites: favoriteRows(stored), showFavorites: true });
    } catch {
      toast('更新收藏失败，请重试');
    }
  },

  onSaveFavorite() {
    const { calculation, result } = this.data;
    if (!calculation || !result) return;
    if (this.data.favorites.length >= MAX_FAVORITES) {
      toast('最多收藏 20 个方案，请先删除旧方案');
      return;
    }
    wx.showModal({
      title: '收藏配速方案',
      editable: true,
      placeholderText: `${result.distance} · ${result.time}`,
      confirmText: '收藏',
      success: (res) => {
        if (!res.confirm || this.data.favorites.length >= MAX_FAVORITES) return;
        const name = Array.from(res.content?.trim() || `${result.distance} · ${result.time}`).slice(0, 24).join('');
        this.persistFavorites([{ id: String(Date.now()), name, calculation }, ...this.data.favorites]);
      },
    });
  },

  onLoadFavorite(e: WechatMiniprogram.TouchEvent) {
    const favorite = this.data.favorites.find(({ id }) => id === e.currentTarget.dataset.id);
    if (favorite && this.restoreCalculation(favorite.calculation)) {
      this.scrollToResult();
    }
  },

  onDeleteFavorite(e: WechatMiniprogram.TouchEvent) {
    const { id } = e.currentTarget.dataset;
    wx.showModal({
      title: '删除这个收藏？',
      confirmText: '删除',
      success: ({ confirm }) => {
        if (confirm) this.persistFavorites(this.data.favorites.filter((favorite) => favorite.id !== id));
      },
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
