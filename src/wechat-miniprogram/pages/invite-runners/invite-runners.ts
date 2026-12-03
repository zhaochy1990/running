import { getInvitationSummary, issueFriendInvitationCode } from '../../services/friend-invitations';
import { userStore } from '../../store/index';
import { openLogin } from '../../utils/authGate';
import { friendInvitationCode, friendInvitationShare, INVITE_RUNNERS_PATH } from '../../utils/friendInvitation';

interface InviteRunnersData {
  status: 'loading' | 'guest' | 'error' | 'ready';
  successfulInvites: number;
  rewardPoints: number;
  code: string;
  codeError: boolean;
  rulesVisible: boolean;
}

interface InviteRunnersHandlers {
  onShow(): void;
  onHide(): void;
  onUnload(): void;
  showShareMenu(code: string): void;
  load(): Promise<void>;
  onLogin(): void;
  onRulesOpen(): void;
  onRulesClose(): void;
  noop(): void;
  onShareAppMessage(): WechatMiniprogram.Page.ICustomShareContent;
  _loadVersion?: number;
}

Page<InviteRunnersData, InviteRunnersHandlers>({
  data: {
    status: 'loading',
    successfulInvites: 0,
    rewardPoints: 0,
    code: '',
    codeError: false,
    rulesVisible: false,
  },

  onShow() {
    void this.load();
  },

  onHide() {
    this._loadVersion = (this._loadVersion ?? 0) + 1;
  },

  onUnload() {
    this._loadVersion = (this._loadVersion ?? 0) + 1;
  },

  async load() {
    const version = (this._loadVersion ?? 0) + 1;
    this._loadVersion = version;
    this.setData({ status: 'loading', code: '', codeError: false });
    wx.hideShareMenu({ menus: ['shareAppMessage', 'shareTimeline'] });
    await userStore.waitForAuth();
    if (version !== this._loadVersion) return;
    if (!userStore.getState().isAuthenticated) {
      this.setData({ status: 'guest' });
      return;
    }
    try {
      const summary = await getInvitationSummary();
      if (version !== this._loadVersion) return;
      const code = friendInvitationCode(summary.code);
      this.setData({
        status: 'ready',
        successfulInvites: summary.successful_invites,
        rewardPoints: summary.reward_points,
        code,
      });
      if (code) {
        this.showShareMenu(code);
        return;
      }
      try {
        const issued = await issueFriendInvitationCode();
        if (version !== this._loadVersion) return;
        const issuedCode = friendInvitationCode(issued.code);
        this.setData({ code: issuedCode, codeError: !issuedCode });
        this.showShareMenu(issuedCode);
      } catch {
        if (version === this._loadVersion) this.setData({ codeError: true });
      }
    } catch {
      if (version === this._loadVersion) this.setData({ status: 'error' });
    }
  },

  showShareMenu(code) {
    if (code) wx.showShareMenu({ menus: ['shareAppMessage'] });
  },

  onLogin() {
    openLogin(INVITE_RUNNERS_PATH);
  },

  onRulesOpen() {
    this.setData({ rulesVisible: true });
  },

  onRulesClose() {
    this.setData({ rulesVisible: false });
  },

  noop() {},

  onShareAppMessage() {
    return friendInvitationShare(this.data.code);
  },
});
