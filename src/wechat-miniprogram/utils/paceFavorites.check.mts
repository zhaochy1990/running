import assert from 'node:assert/strict';
import { STORAGE_KEYS } from '../constants/config.ts';
import type { Calculation, PaceResult } from './paceCalculator.ts';

type PageUnderTest = {
  data: {
    result: PaceResult | null;
    favorites: { id: string; name: string }[];
    legacyFavoritesCount: number;
    legacyImportMessage: string;
    cardImage: string;
    showCalendar: boolean;
    calendarRanges: { label: string }[];
  };
  setData(data: object): void;
  onLoad(options: { share?: string; favoriteDraft?: string }): void;
  restoreCalculation(calculation: Calculation): boolean;
  onShow(): void;
  onHide(): void;
  onUnload(): void;
  onSaveFavorite(): Promise<void>;
  onLoadFavorite(event: { currentTarget: { dataset: { id: string } } }): void;
  onDeleteFavorite(event: { currentTarget: { dataset: { id: string } } }): Promise<void>;
  onImportLegacyFavorites(): Promise<void>;
  onOpenCard(): void;
  onOpenCalendar(): void;
  onShareAppMessage(): { path: string };
};
type TestRequest = {
  method: string;
  url: string;
  data: unknown;
  header: Record<string, string>;
  success(response: { statusCode: number; data: object; header: object }): void;
  fail(error: object): void;
};
type Modal = {
  title: string;
  content?: string;
  success(result: { confirm: boolean; content?: string }): void;
};

const legacyKey = 'stride.pace-calculator.favorites.v1';
const storage = new Map<string, unknown>();
const favoriteRequests: TestRequest[] = [];
const modals: Modal[] = [];
const notifications: string[] = [];
const navigation: string[] = [];
const canvas = {
  getContext: () => ({
    scale: () => undefined,
    fillRect: () => undefined,
    fillText: () => undefined,
    measureText: () => ({ width: 0 }),
  }),
  createImage: () => ({
    onerror() {},
    set src(_path: string) { this.onerror(); },
  }),
};
let page!: PageUnderTest;
Object.assign(globalThis, {
  Page: (definition: PageUnderTest) => { page = definition; },
  wx: {
    getStorageSync: (key: string) => structuredClone(storage.get(key)),
    setStorageSync: (key: string, value: unknown) => storage.set(key, structuredClone(value)),
    removeStorageSync: (key: string) => storage.delete(key),
    nextTick: (callback: () => void) => callback(),
    pageScrollTo: () => undefined,
    showToast: ({ title }: { title: string }) => notifications.push(title),
    showModal: (modal: Modal) => modals.push(modal),
    navigateTo: ({ url }: { url: string }) => navigation.push(url),
    createSelectorQuery: () => ({
      select: () => ({
        fields: (_options: object, callback: (result: object) => void) => ({
          exec: () => callback({ node: canvas }),
        }),
      }),
    }),
    canvasToTempFilePath: (options: { success(result: { tempFilePath: string }): void }) => {
      options.success({ tempFilePath: '/tmp/pace-card.png' });
    },
    request: (request: TestRequest) => {
      favoriteRequests.push(request);
    },
  },
});

await import('../pages/pace-calculator/pace-calculator.ts');
const { userStore } = await import('../store/user.ts');
const { beginRequestSession } = await import('../services/request.ts');
page.setData = (data) => Object.assign(page.data, data);

function signIn(id: string) {
  beginRequestSession();
  storage.set(STORAGE_KEYS.TOKEN, id);
  storage.set(STORAGE_KEYS.REFRESH_TOKEN, 'refresh');
  storage.set(STORAGE_KEYS.TOKEN_EXPIRES_AT, Date.now() / 1000 + 3600);
  userStore.setUser({ id, wechat_bound: true });
}

const flush = () => new Promise<void>((resolve) => setImmediate(resolve));
async function takeRequest(method: string, token: string, id?: string) {
  await flush();
  const request = favoriteRequests.shift();
  assert.ok(request, `expected ${method} request for ${token}`);
  assert.equal(request.method, method);
  const path = '/api/users/me/pace-calculator/favorites' + (id ? `/${id}` : '');
  assert.equal(new URL(request.url).pathname, path);
  assert.equal(request.header.Authorization, `Bearer ${token}`);
  return request;
}
function respond(request: TestRequest, statusCode: number, data: object = {}) {
  request.success({ statusCode, data, header: {} });
}
function acceptModal(expected: string, content?: string) {
  const modal = modals.shift();
  assert.ok(modal);
  assert.equal(modal.title, expected);
  modal.success({ confirm: true, content });
}

const calculation = { mode: 'time', distance: '10', time: '', pace: '5:00' };
const favoriteA = { id: '11', name: 'A 的方案', created_at: '2026-12-03T01:00:00Z', calculation };
const favoriteB = { ...favoriteA, id: '12', name: 'B 的方案' };
const share = '1~time~10~~300';
page.onLoad({ share });
page.onShow();
await flush();
assert.equal(page.data.result?.time, '50:00');
assert.equal(page.onShareAppMessage().path.split('share=')[1], share);
assert.deepEqual(favoriteRequests, []);
const guestSave = page.onSaveFavorite();
acceptModal('登录后收藏');
await guestSave;
assert.match(navigation[0], /\/pages\/login\/login\?redirect=/);

signIn('A');
respond(await takeRequest('GET', 'A'), 200, { favorites: [favoriteA] });
await flush();
assert.equal(page.data.favorites[0]?.id, '11');
page.onHide();
page.onShow();
const outdatedA = await takeRequest('GET', 'A');
page.onHide();
page.onShow();
respond(outdatedA, 200, { favorites: [favoriteA] });
respond(await takeRequest('GET', 'A'), 200, { favorites: [] });
await flush();
assert.deepEqual(page.data.favorites, []);
page.onHide();
page.onShow();
const staleA = await takeRequest('GET', 'A');
beginRequestSession();
storage.set(STORAGE_KEYS.TOKEN, 'B-provisional');
page.onHide();
page.onShow();
await flush();
assert.deepEqual(page.data.favorites, []);
assert.equal(favoriteRequests.length, 0);
signIn('B');
assert.deepEqual(page.data.favorites, []);
respond(await takeRequest('GET', 'B'), 200, { favorites: [favoriteB] });
respond(staleA, 200, { favorites: [favoriteA] });
await flush();
assert.deepEqual(page.data.favorites.map(({ id }) => id), ['12']);

const saving = page.onSaveFavorite();
acceptModal('收藏配速方案', '保存失败');
respond(await takeRequest('POST', 'B'), 503);
await saving;
assert.deepEqual(page.data.favorites.map(({ id }) => id), ['12']);
assert.equal(notifications.at(-1), '保存收藏失败，请重试');

const deleting = page.onDeleteFavorite({ currentTarget: { dataset: { id: '12' } } });
acceptModal('删除这个收藏？');
respond(await takeRequest('DELETE', 'B', '12'), 503);
await deleting;
assert.deepEqual(page.data.favorites.map(({ id }) => id), ['12']);
assert.equal(notifications.at(-1), '删除收藏失败，请重试');
const legacyCalc = {
  mode: 'segment',
  segments: [{ end: '5', pace: '5:00', terrain: '上坡', note: '补水' }, { end: '10', pace: '4:45' }],
} satisfies Calculation;
const legacy = [
  { id: '1711234567890', name: '旧分段', calculation: legacyCalc },
  { id: '1711234567889', name: '旧用时', calculation },
  { id: '1711234567888', name: '旧配速', calculation: { mode: 'pace', distance: '10', time: '0:47:55', pace: '' } },
];
const legacyCloud = [
  { ...favoriteB, ...legacy[0], id: '13' },
  { ...favoriteB, ...legacy[1], id: '14' },
];
storage.set(legacyKey, structuredClone(legacy));
page.onHide();
page.onShow();
respond(await takeRequest('GET', 'B'), 200, { favorites: [favoriteB] });
await flush();
assert.equal(page.data.legacyFavoritesCount, 3);
assert.equal(favoriteRequests.length, 0);
assert.equal(modals.length, 0);

const firstImport = page.onImportLegacyFavorites();
acceptModal('导入本机收藏');
const firstLegacy = await takeRequest('POST', 'B');
assert.deepEqual(firstLegacy.data, { name: legacy[0].name, calculation: legacyCalc });
respond(firstLegacy, 201, legacyCloud[0]);
respond(await takeRequest('POST', 'B'), 401);
await flush();
const refresh = favoriteRequests.shift();
assert.ok(refresh);
assert.equal(new URL(refresh.url).pathname, '/api/auth/refresh');
respond(refresh, 200, { access_token: 'B', refresh_token: 'refreshed', expires_in: 3600 });
const lostConfirmation = await takeRequest('POST', 'B');
lostConfirmation.fail({ errMsg: 'network unavailable' });
await firstImport;
assert.deepEqual(storage.get(legacyKey), legacy.slice(1));
assert.match(page.data.legacyImportMessage, /已确认 1 条，剩余 2 条.*导入中断/);

const retryImport = page.onImportLegacyFavorites();
acceptModal('导入本机收藏');
const retry = await takeRequest('POST', 'B');
assert.deepEqual(retry.data, lostConfirmation.data);
respond(retry, 200, legacyCloud[1]);
respond(await takeRequest('POST', 'B'), 409, { code: 'pace_favorite_limit' });
await retryImport;
assert.deepEqual(storage.get(legacyKey), legacy.slice(2));
assert.match(page.data.legacyImportMessage, /已确认 1 条，剩余 1 条.*已满/);
assert.deepEqual(page.data.favorites.map(({ id }) => id), ['14', '13', '12']);

page.onLoadFavorite({ currentTarget: { dataset: { id: '13' } } });
assert.equal(page.data.result?.time, '48:45');
assert.equal(page.data.result?.rows[0].terrain, '上坡');
assert.equal(page.data.result?.rows[0].note, '补水');
page.onOpenCard();
await flush();
assert.equal(page.data.cardImage, '/tmp/pace-card.png');

const savedFavorite = { ...favoriteB, id: '15', name: '新收藏', calculation: legacyCalc };
const successfulSave = page.onSaveFavorite();
acceptModal('收藏配速方案', savedFavorite.name);
const savingRequest = await takeRequest('POST', 'B');
assert.deepEqual(savingRequest.data, { name: savedFavorite.name, calculation: legacyCalc });
assert.equal(page.data.favorites.some(({ id }) => id === '15'), false);
respond(savingRequest, 201, savedFavorite);
await successfulSave;
assert.equal(page.data.favorites[0]?.id, '15');

const successfulDelete = page.onDeleteFavorite({ currentTarget: { dataset: { id: '15' } } });
acceptModal('删除这个收藏？');
const deletingRequest = await takeRequest('DELETE', 'B', '15');
assert.equal(page.data.favorites[0]?.id, '15');
respond(deletingRequest, 204);
await successfulDelete;
assert.equal(page.data.favorites.some(({ id }) => id === '15'), false);

page.onOpenCalendar();
assert.equal(page.data.showCalendar, true);
assert.equal(page.data.calendarRanges.length, 2);
userStore.clear();
assert.equal(page.data.showCalendar, false);
assert.deepEqual(page.data.calendarRanges, []);
assert.deepEqual(page.data.favorites, []);
assert.equal(page.data.result, null);
assert.equal(page.data.cardImage, '');
assert.deepEqual(storage.get(legacyKey), legacy.slice(2));

assert.equal(page.restoreCalculation(legacyCalc), true);
const guestWithSegment = page.onSaveFavorite();
acceptModal('登录后收藏');
await guestWithSegment;
const redirect = new URL(navigation.at(-1)!, 'https://fixture.test').searchParams.get('redirect');
assert.match(redirect ?? '', /favoriteDraft=1$/);
page.onUnload();
page.setData({ result: null });
page.onLoad({ favoriteDraft: '1' });
assert.equal(page.data.result?.rows[0].terrain, '上坡');
assert.equal(page.data.result?.rows[0].note, '补水');
page.onUnload();
console.log('paceFavorites.check: all assertions passed');
