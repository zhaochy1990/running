export const INVITE_RUNNERS_PATH = '/pages/invite-runners/invite-runners';
export const FRIEND_INVITATION_PATH = '/pages/friend-invitation/friend-invitation';
export const WECHAT_FRIEND_CHANNEL = 'wechat_friend';

const PENDING_INVITATION_KEY = 'stride:pending-friend-invitation';
const FRIEND_INVITATION_CODE = /^[A-Za-z0-9_-]{32}$/;

interface PendingInvitation {
  code: string;
  token: string;
  expiresAt: number;
}

export function friendInvitationCode(value: string | undefined): string {
  return value && FRIEND_INVITATION_CODE.test(value) ? value : '';
}

export function friendInvitationPath(code?: string): string {
  const safeCode = friendInvitationCode(code);
  return safeCode
    ? `${FRIEND_INVITATION_PATH}?channel=${WECHAT_FRIEND_CHANNEL}&code=${safeCode}`
    : FRIEND_INVITATION_PATH;
}

export function friendInvitationShare(code?: string): WechatMiniprogram.Page.ICustomShareContent {
  return {
    title: '砺跑AI教练',
    path: friendInvitationPath(code),
    imageUrl: '/assets/branding/friend-invitation.png',
  };
}

export function getPendingInvitation(now = Date.now()): PendingInvitation | undefined {
  const value = wx.getStorageSync<Partial<PendingInvitation> | undefined>(PENDING_INVITATION_KEY);
  if (!value) return undefined;
  if (typeof value.code === 'string' && friendInvitationCode(value.code) &&
      typeof value.token === 'string' && value.token &&
      typeof value.expiresAt === 'number' && Number.isFinite(value.expiresAt) && value.expiresAt > now) {
    return { code: value.code, token: value.token, expiresAt: value.expiresAt };
  }
  wx.removeStorageSync(PENDING_INVITATION_KEY);
  return undefined;
}

export function savePendingInvitation(code: string, token: string, expiresAt: string): boolean {
  const timestamp = Date.parse(expiresAt);
  if (!friendInvitationCode(code) || !token || !Number.isFinite(timestamp) || timestamp <= Date.now()) return false;
  wx.setStorageSync(PENDING_INVITATION_KEY, { code, token, expiresAt: timestamp });
  return true;
}

export function clearPendingInvitation(token: string): void {
  if (getPendingInvitation()?.token === token) wx.removeStorageSync(PENDING_INVITATION_KEY);
}
