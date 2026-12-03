import assert from 'node:assert/strict';
import { wechatBindPhone } from '../services/auth.ts';
import {
  acceptFriendInvitation,
  getInvitationSummary,
  validateFriendInvitation,
} from '../services/friend-invitations.ts';
import {
  clearPendingInvitation,
  friendInvitationPath,
  friendInvitationShare,
  getPendingInvitation,
  savePendingInvitation,
} from './friendInvitation.ts';

const storage = new Map<string, unknown>();
const requests: Array<{ url: string; data: unknown; header: Record<string, string> }> = [];
const code = '0123456789abcdefghijklmnopqrst-_';
const secondCode = 'x'.repeat(32);
const token = 'accepted-registration-token';
const now = Date.parse('2026-12-03T01:00:00Z');
const expiry = '2026-12-10T01:00:00Z';
const realNow = Date.now;
const onboardingRedirects: string[] = [];
const loginRedirects: string[] = [];
const acceptResponses = new Map<string, (res: unknown) => void>();
let deferAcceptance = false;
let rejectMemberReads = false;
let recoveryAttempts = 0;
let recoverSession = async () => false;
Date.now = () => now;
Object.assign(globalThis, {
  wx: {
    getStorageSync: (key: string) => storage.get(key),
    setStorageSync: (key: string, value: unknown) => storage.set(key, value),
    removeStorageSync: (key: string) => storage.delete(key),
    login: async () => ({ code: 'wx-login-code' }),
    showToast: () => undefined,
    redirectTo: ({ url }: { url: string }) => onboardingRedirects.push(url),
    navigateTo: ({ url }: { url: string }) => loginRedirects.push(url),
    request: (options: (typeof requests)[number] & { success(res: unknown): void }) => {
      requests.push(options);
      if (rejectMemberReads && /\/(points|profile|refresh)(\?|$)/.test(options.url)) {
        options.success({ statusCode: 401, data: {}, header: {} });
        return;
      }
      if (deferAcceptance && options.url.endsWith('/invitations/accept')) {
        const code = (options.data as { code: string }).code;
        acceptResponses.set(code, (res) => options.success(res));
        return;
      }
      const data = options.url.endsWith('/invitations/accept')
        ? { valid: true, invitation_token: token, expires_at: expiry }
        : options.url.endsWith('/invitations/validate')
          ? { valid: true }
          : options.url.endsWith('/oauth/token')
            ? { access_token: 'access', refresh_token: 'refresh', expires_in: 3600, registered: true }
            : options.url.endsWith('/invitations')
              ? { code, successful_invites: 2, reward_points: 20 }
              : options.url.endsWith('/points')
                ? { transactions: [{ type: 'earn_register', amount: 5 }] }
                : { id: 'new-runner' };
      options.success({ statusCode: 200, data, header: {} });
    },
  },
  getApp: () => ({ recoverSession: () => { recoveryAttempts++; return recoverSession(); } }),
});

async function capturePage<T extends { data: object }>(loadPage: () => Promise<unknown>): Promise<() => T> {
  let definition: T | undefined;
  Object.assign(globalThis, { Page: (page: T) => { definition = page; } });
  await loadPage();
  const page = definition;
  if (!page) throw new Error('page registration missing');
  return () => ({
    ...page,
    data: { ...page.data },
    setData(patch: Partial<T['data']>) { Object.assign(this.data, patch); },
  });
}

interface LoginPage {
  data: { tab: 'phone'; agreed: boolean; phone: string; code: string };
  onLoad(query: { redirect: string }): void;
  onLoginTap(): Promise<void>;
}

interface LandingPage {
  data: { account: string; invitation: string };
  onLoad(query: { channel: string; code: string }): void;
  load(): Promise<void>;
  onOrdinaryLogin(): void;
  onAccept(): Promise<void>;
  onHide(): void;
  onShow(): void;
}

try {
  assert.deepEqual(friendInvitationShare(code), {
    title: '砺跑AI教练',
    imageUrl: '/assets/branding/friend-invitation.png',
    path: `/pages/friend-invitation/friend-invitation?channel=wechat_friend&code=${code}`,
  });
  assert.equal(friendInvitationShare().path, '/pages/friend-invitation/friend-invitation');

  assert.equal((await validateFriendInvitation(code)).valid, true);
  assert.equal(requests[0].header.Authorization, undefined);
  assert.deepEqual(requests[0].data, { channel: 'wechat_friend', code });
  assert.equal(getPendingInvitation(), undefined);

  const accepted = await acceptFriendInvitation(code);
  assert.equal(requests[1].header.Authorization, undefined);
  assert.deepEqual(requests[1].data, { channel: 'wechat_friend', code });
  if (!accepted.invitation_token || !accepted.expires_at) throw new Error('missing acceptance');
  savePendingInvitation(code, accepted.invitation_token, accepted.expires_at);
  assert.equal(getPendingInvitation(Date.parse(expiry) - 1)?.token, token);

  const result = await wechatBindPhone('13800138000', '123456', getPendingInvitation()?.token);
  assert.equal(result.registered, true);
  assert.equal((requests[2].data as Record<string, unknown>).invitation_token, token);
  assert.deepEqual(await getInvitationSummary(), { code, successful_invites: 2, reward_points: 20 });
  assert.equal(requests[4].header.Authorization, 'Bearer access');

  savePendingInvitation(secondCode, 'newer-token', expiry);
  clearPendingInvitation(token);
  assert.equal(getPendingInvitation()?.code, secondCode);
  assert.equal(getPendingInvitation(Date.parse(expiry)), undefined);
  assert.equal(getPendingInvitation(), undefined);
  await wechatBindPhone('13800138000', '123456', getPendingInvitation()?.token);
  assert.equal(Object.hasOwn(requests[5].data as object, 'invitation_token'), false);

  const newLogin = await capturePage<LoginPage>(() => import('../pages/login/login.ts'));
  const newLanding = await capturePage<LandingPage>(() => import('../pages/friend-invitation/friend-invitation.ts'));
  const { userStore } = await import('../store/index.ts');
  userStore.setLoading(false);

  const loginA = newLogin();
  Object.assign(loginA.data, { tab: 'phone', agreed: true, phone: '13800138000', code: '123456' });
  savePendingInvitation(code, token, expiry);
  loginA.onLoad({ redirect: encodeURIComponent(friendInvitationPath(code)) });
  savePendingInvitation(secondCode, 'newer-token', expiry);
  await loginA.onLoginTap();
  assert.equal((requests.findLast((request) => request.url.endsWith('/oauth/token'))?.data as Record<string, unknown>).invitation_token, token);
  assert.equal(getPendingInvitation()?.code, secondCode);

  const recoveredLogin = newLogin();
  Object.assign(recoveredLogin.data, { tab: 'phone', agreed: true, phone: '13800138000', code: '123456' });
  clearPendingInvitation('newer-token');
  recoveredLogin.onLoad({ redirect: encodeURIComponent('/pages/checkin/checkin') });
  savePendingInvitation(secondCode, 'newer-token', expiry);
  await recoveredLogin.onLoginTap();
  assert.equal((requests.findLast((request) => request.url.endsWith('/oauth/token'))?.data as Record<string, unknown>).invitation_token, 'newer-token');
  assert.equal(getPendingInvitation(), undefined);
  await new Promise((resolve) => setTimeout(resolve, 1020));
  assert.deepEqual(onboardingRedirects, [code, secondCode].map((value) =>
    `/pages/onboarding/onboarding?redirect=${encodeURIComponent(friendInvitationPath(value))}`,
  ));

  rejectMemberReads = true;
  const landing = newLanding();
  landing.onLoad({ channel: 'wechat_friend', code });
  await landing.load();
  assert.equal(recoveryAttempts, 1);
  assert.equal(landing.data.account, 'guest');
  assert.equal(landing.data.invitation, 'valid');
  landing.onOrdinaryLogin();
  assert.deepEqual(loginRedirects, [`/pages/login/login?redirect=${encodeURIComponent(friendInvitationPath(code))}&skipInvitation=1`]);

  deferAcceptance = true;
  const acceptA = landing.onAccept();
  landing.onHide();
  finishAcceptance(code, token);
  await acceptA;
  assert.equal(getPendingInvitation()?.token, token);
  assert.equal(loginRedirects.length, 1);
  clearPendingInvitation(token);
  await landing.load();

  const lateAcceptance = landing.onAccept();
  const otherLanding = newLanding();
  otherLanding.onLoad({ channel: 'wechat_friend', code: secondCode });
  await otherLanding.load();
  const latestAcceptance = otherLanding.onAccept();
  finishAcceptance(secondCode, 'newest-token');
  await latestAcceptance;
  finishAcceptance(code, token);
  await lateAcceptance;
  assert.equal(getPendingInvitation()?.token, 'newest-token');

  clearPendingInvitation('newest-token');
  await landing.load();
  await otherLanding.load();
  const delayedValid = landing.onAccept();
  const newerInvalid = otherLanding.onAccept();
  finishAcceptance(secondCode, undefined);
  await newerInvalid;
  finishAcceptance(code, token);
  await delayedValid;
  assert.equal(otherLanding.data.invitation, 'invalid');
  assert.equal(getPendingInvitation()?.token, token);

  const member = await wechatBindPhone('13800138000', '123456');
  userStore.setUser(member.user);
  const resumingLanding = newLanding();
  resumingLanding.onLoad({ channel: 'wechat_friend', code });
  let finishRecovery: (value: boolean) => void = () => { throw new Error('recovery did not start'); };
  recoverSession = () => new Promise((resolve) => { finishRecovery = resolve; });
  const loading = resumingLanding.load();
  await new Promise<void>((resolve) => setImmediate(resolve));
  resumingLanding.onHide();
  resumingLanding.onShow();
  await new Promise<void>((resolve) => setImmediate(resolve));
  assert.equal(resumingLanding.data.account, 'member');
  rejectMemberReads = false;
  const restored = await wechatBindPhone('13800138000', '123456');
  userStore.setUser(restored.user);
  finishRecovery(true);
  await loading;
  await new Promise<void>((resolve) => setImmediate(resolve));
  assert.equal(resumingLanding.data.account, 'member');
  assert.equal(recoveryAttempts, 2);
} finally {
  Date.now = realNow;
}

function finishAcceptance(code: string, invitationToken: string | undefined): void {
  const reply = acceptResponses.get(code);
  assert.ok(reply);
  acceptResponses.delete(code);
  const data = invitationToken ? { valid: true, invitation_token: invitationToken, expires_at: expiry } : { valid: false };
  reply({ statusCode: 200, header: {}, data });
}

console.log('friendInvitation.check: all assertions passed');
