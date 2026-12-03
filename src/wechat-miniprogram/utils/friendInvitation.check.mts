import assert from 'node:assert/strict';
import { wechatBindPhone } from '../services/auth.ts';
import {
  acceptFriendInvitation,
  getInvitationSummary,
  validateFriendInvitation,
} from '../services/friend-invitations.ts';
import {
  clearPendingInvitation,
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
Date.now = () => now;
Object.assign(globalThis, {
  wx: {
    getStorageSync: (key: string) => storage.get(key),
    setStorageSync: (key: string, value: unknown) => storage.set(key, value),
    removeStorageSync: (key: string) => storage.delete(key),
    login: async () => ({ code: 'wx-login-code' }),
    request: (options: (typeof requests)[number] & { success(res: unknown): void }) => {
      requests.push(options);
      const data = options.url.endsWith('/invitations/accept')
        ? { valid: true, invitation_token: token, expires_at: expiry }
        : options.url.endsWith('/invitations/validate')
          ? { valid: true }
          : options.url.endsWith('/oauth/token')
            ? { access_token: 'access', refresh_token: 'refresh', expires_in: 3600, registered: true }
            : options.url.endsWith('/invitations')
              ? { code, successful_invites: 2, reward_points: 20 }
              : { id: 'new-runner' };
      options.success({ statusCode: 200, data, header: {} });
    },
  },
});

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
} finally {
  Date.now = realNow;
}

console.log('friendInvitation.check: all assertions passed');
