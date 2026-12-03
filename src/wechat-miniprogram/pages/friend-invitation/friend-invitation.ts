import { acceptFriendInvitation, validateFriendInvitation } from '../../services/friend-invitations';
import { listPointsLedger } from '../../services/points';
import { getMyProfile } from '../../services/profile';
import { ApiError, requestSessionVersion } from '../../services/request';
import { userStore } from '../../store/index';
import { openLogin } from '../../utils/authGate';
import {
  friendInvitationCode,
  friendInvitationPath,
  friendInvitationShare,
  getPendingInvitation,
  savePendingInvitation,
  WECHAT_FRIEND_CHANNEL,
} from '../../utils/friendInvitation';

interface FriendInvitationData {
  account: 'loading' | 'guest' | 'member';
  invitation: 'none' | 'checking' | 'valid' | 'accepted' | 'invalid' | 'unavailable';
  accepting: boolean;
  rewards: 'loading' | 'ready' | 'error';
  registeredPoints: number;
  watchPoints: number;
  watchReady: boolean;
}

interface FriendInvitationHandlers {
  onLoad(query: Record<string, string | undefined>): void;
  onShow(): void;
  onHide(): void;
  onUnload(): void;
  onReload(): void;
  load(allowSessionRecovery?: boolean): Promise<void>;
  onAccept(): Promise<void>;
  onOrdinaryLogin(): void;
  onBindWatch(): void;
  onPoints(): void;
  onHome(): void;
  onShareAppMessage(): WechatMiniprogram.Page.ICustomShareContent;
  _code?: string;
  _hasFriendLink?: boolean;
  _visible?: boolean;
  _unloaded?: boolean;
  _loadVersion?: number;
}

let acceptanceSequence = 0;
let mostRecentSavedAcceptance = 0;
let sessionRecovery: Promise<boolean> | undefined;

Page<FriendInvitationData, FriendInvitationHandlers>({
  data: {
    account: 'loading',
    invitation: 'none',
    accepting: false,
    rewards: 'loading',
    registeredPoints: 0,
    watchPoints: 0,
    watchReady: false,
  },

  onLoad(query) {
    this._hasFriendLink = query.channel === WECHAT_FRIEND_CHANNEL;
    this._code = this._hasFriendLink ? friendInvitationCode(query.code) : '';
  },

  onShow() {
    this._visible = true;
    this.onReload();
  },

  onReload() {
    void this.load();
  },

  onHide() {
    this._visible = false;
  },

  onUnload() {
    this._unloaded = true;
    this._visible = false;
    this._loadVersion = (this._loadVersion ?? 0) + 1;
  },

  async load(allowSessionRecovery = true) {
    const version = (this._loadVersion ?? 0) + 1;
    this._loadVersion = version;
    await userStore.waitForAuth();
    if (sessionRecovery) {
      await sessionRecovery;
      allowSessionRecovery = false;
    }
    if (version !== this._loadVersion) return;
    const session = userStore.getAuthenticatedSession();
    if (!session) {
      const code = this._code;
      const pending = getPendingInvitation();
      if (pending && pending.code === code) {
        this.setData({ account: 'guest', invitation: 'accepted' });
        return;
      }
      if (!code) {
        this.setData({ account: 'guest', invitation: this._hasFriendLink ? 'invalid' : 'none' });
        return;
      }
      this.setData({ account: 'guest', invitation: 'checking' });
      try {
        const validation = await validateFriendInvitation(code);
        if (version !== this._loadVersion) return;
        this.setData({ invitation: validation.valid ? 'valid' : 'invalid' });
      } catch {
        if (version === this._loadVersion) this.setData({ invitation: 'unavailable' });
      }
      return;
    }

    this.setData({ account: 'member', rewards: 'loading', registeredPoints: 0, watchPoints: 0, watchReady: false });
    try {
      const [points, profile] = await Promise.all([loadNewcomerRewards(), getMyProfile(false)]);
      if (version !== this._loadVersion) return;
      if (session.version !== userStore.getAuthenticatedSession()?.version) return this.load(allowSessionRecovery);
      this.setData({ rewards: 'ready', watchReady: profile.onboarding?.watch_ready === true, ...points });
    } catch (err) {
      if (version !== this._loadVersion) return;
      if (session.version !== userStore.getAuthenticatedSession()?.version) {
        return this.load(allowSessionRecovery);
      }
      if (err instanceof ApiError && err.statusCode === 401) {
        await recoverExpiredSession(allowSessionRecovery);
        if (version === this._loadVersion) return this.load(false);
        return;
      }
      this.setData({ rewards: 'error' });
    }
  },

  async onAccept() {
    if (this.data.accepting || this.data.account !== 'guest') return;
    if (sessionRecovery || userStore.getAuthenticatedSession()) {
      this.onReload();
      return;
    }
    const code = this._code;
    const pending = getPendingInvitation();
    if (this.data.invitation === 'accepted' && pending && pending.code === code) {
      openLogin(friendInvitationPath(pending.code));
      return;
    }
    if (!code || !['valid', 'accepted'].includes(this.data.invitation)) return;
    this.setData({ accepting: true });
    const attempt = ++acceptanceSequence;
    const session = requestSessionVersion;
    try {
      const result = await acceptFriendInvitation(code);
      if (requestSessionVersion !== session || attempt < mostRecentSavedAcceptance) return;
      if (!result.valid) {
        if (!this._unloaded) this.setData({ invitation: 'invalid' });
        return;
      }
      if (!result.invitation_token || !result.expires_at ||
          !savePendingInvitation(code, result.invitation_token, result.expires_at)) {
        if (!this._unloaded) this.setData({ invitation: 'unavailable' });
        return;
      }
      mostRecentSavedAcceptance = attempt;
      if (!this._unloaded) {
        this._loadVersion = (this._loadVersion ?? 0) + 1;
        this.setData({ invitation: 'accepted' });
      }
      if (this._visible) openLogin(friendInvitationPath(code));
    } catch {
      if (!this._unloaded && attempt > mostRecentSavedAcceptance && requestSessionVersion === session) {
        this.setData({ invitation: 'unavailable' });
      }
    } finally {
      if (!this._unloaded) this.setData({ accepting: false });
    }
  },

  onOrdinaryLogin() {
    if (this.data.accepting) return;
    if (sessionRecovery || userStore.getAuthenticatedSession()) {
      this.onReload();
      return;
    }
    openLogin(friendInvitationPath(this._code), { skipInvitation: true });
  },

  onBindWatch() {
    wx.navigateTo({ url: `/pages/watch/watch?redirect=${encodeURIComponent(friendInvitationPath(this._code))}` });
  },

  onPoints() {
    wx.navigateTo({ url: '/pages/points-detail/points-detail' });
  },

  onHome() {
    wx.switchTab({ url: '/pages/coach/coach' });
  },

  onShareAppMessage() {
    return friendInvitationShare(this._code);
  },
});

async function recoverExpiredSession(allowRecovery: boolean): Promise<void> {
  if (!sessionRecovery) {
    userStore.clear();
    if (!allowRecovery) return;
    sessionRecovery = getApp<IAppOption>()?.recoverSession?.()
      ?.catch(() => false)
      .finally(() => { sessionRecovery = undefined; });
  }
  await sessionRecovery;
}

async function loadNewcomerRewards(): Promise<{ registeredPoints: number; watchPoints: number }> {
  let registeredPoints = 0;
  let watchPoints = 0;
  let cursor: string | undefined;
  do {
    const page = await listPointsLedger(cursor, false);
    for (const transaction of page.transactions) {
      if (transaction.type === 'earn_register') registeredPoints = transaction.amount;
      if (transaction.type === 'earn_watch_bind') watchPoints = transaction.amount;
    }
    cursor = page.next_cursor || undefined;
  } while (cursor && (!registeredPoints || !watchPoints));
  return { registeredPoints, watchPoints };
}
