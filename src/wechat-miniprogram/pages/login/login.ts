import { sendBindPhoneCode, wechatBindAccount, wechatBindPhone } from '../../services/auth';
import { userStore } from '../../store/index';
import { clearPendingInvitation, FRIEND_INVITATION_PATH, friendInvitationPath, getPendingInvitation } from '../../utils/friendInvitation';
import { friendlyApiError } from '../../utils/friendlyError';
import { sanitizeRedirect } from '../../utils/redirect';
import { defaultShareAppMessage, defaultShareTimeline } from '../../utils/share';

// 手机号验证码登录的特性开关（issue #335）：auth-service 的新 grant
// wechat_phone_bind 已上线后置 true；auth 回滚/未上线的窗口期置 false，
// 登录页回落到默认邮箱 tab，手机号 tab 禁用。
const PHONE_LOGIN_AVAILABLE = true;

// 验证码倒计时时长（秒），与设计稿「52 秒后重发」的禁用倒计时文案一致
const CODE_RESEND_SECONDS = 60;

type LoginTab = 'email' | 'phone';
type FocusField = '' | 'email' | 'password' | 'phone' | 'code';

interface LoginPageData {
  tab: LoginTab;
  // 手机号登录特性开关暴露给 WXML：关闭时隐藏手机号 tab 按钮
  phoneEnabled: boolean;
  email: string;
  password: string;
  showPassword: boolean;
  phone: string;
  code: string;
  codeCountdown: number;
  focusField: FocusField;
  loading: boolean;
  errorMsg: string;
  // 协议勾选状态：默认不勾选，须用户主动勾选（微信审核：不允许默示同意）
  agreed: boolean;
}

// 页面自定义方法（TCustom 泛型，供 this 类型收窄）
interface LoginPageHandlers {
  onLoad(options: Record<string, string | undefined>): void;
  /** 暂不登录（游客模式出口）：回教练首页游客态 */
  onSkipTap(): void;
  onShareAppMessage(): WechatMiniprogram.Page.ICustomShareContent;
  onShareTimeline(): WechatMiniprogram.Page.ICustomTimelineContent;
  onSwitchTab(e: WechatMiniprogram.TouchEvent): void;
  onFieldFocus(e: WechatMiniprogram.TouchEvent): void;
  onFieldBlur(): void;
  onEmailInput(e: WechatMiniprogram.Input): void;
  onPasswordInput(e: WechatMiniprogram.Input): void;
  onTogglePassword(): void;
  onForgotPasswordTap(): void;
  onPhoneInput(e: WechatMiniprogram.Input): void;
  onCodeInput(e: WechatMiniprogram.Input): void;
  onGetCode(): Promise<void>;
  startCodeCountdown(): void;
  onLoginTap(): Promise<void>;
  submitEmail(): Promise<void>;
  submitPhone(): Promise<void>;
  onTermsTap(): void;
  onPrivacyTap(): void;
  onToggleAgreement(): void;
  navigateAfterLogin(registered: boolean): void;
  /** 登录回跳目标（sanitizeRedirect 校验过的完整 path+query），空串 = 无回跳 */
  _redirect?: string;
  _pendingInvitation?: ReturnType<typeof getPendingInvitation>;
  _fromFriendCard?: boolean;
  _skipInvitation?: boolean;
}

// 倒计时 timer（页面实例卸载时清理，避免残留定时器）
let codeTimer: ReturnType<typeof setInterval> | null = null;

const EMAIL_RE = /^[^\s@]+@[^\s@]+\.[^\s@]+$/;
const PHONE_RE = /^1\d{10}$/;

Page<LoginPageData, LoginPageHandlers>({
  onShareAppMessage: defaultShareAppMessage,
  onShareTimeline: defaultShareTimeline,
  data: {
    // 默认手机号 tab（开关开启时）：新用户无需已有账号即可注册；邮箱密码 tab
    // 保留给老用户。开关关闭时回落邮箱 tab 并隐藏手机号 tab 按钮。
    phoneEnabled: PHONE_LOGIN_AVAILABLE,
    tab: PHONE_LOGIN_AVAILABLE ? ('phone' as LoginTab) : ('email' as LoginTab),
    email: '',
    password: '',
    showPassword: false,
    phone: '',
    code: '',
    codeCountdown: 0,
    focusField: '',
    loading: false,
    errorMsg: '',
    agreed: false,
  },

  onUnload() {
    if (codeTimer) {
      clearInterval(codeTimer);
      codeTimer = null;
    }
  },

  onLoad(options: Record<string, string | undefined>) {
    this._redirect = sanitizeRedirect(options.redirect);
    this._skipInvitation = options.skipInvitation === '1';
    this._fromFriendCard = this._redirect.startsWith(`${FRIEND_INVITATION_PATH}?`);
    if (this._fromFriendCard && !this._skipInvitation) {
      const pending = getPendingInvitation();
      if (pending && this._redirect === friendInvitationPath(pending.code)) this._pendingInvitation = pending;
    }
  },

  // 登录成功后的统一落点（issue #702）：新注册一律先进 onboarding（资料必填，
  // ADR 0013），来源 redirect 透传给 onboarding 页、完成后回跳——游客态注册几乎
  // 都从 authGate/401 兜底带 redirect 进来，不透传会跳过 onboarding 直接回来源页；
  // 老用户有 redirect 优先 reLaunch 回目标页，否则进 coach 首页。
  navigateAfterLogin(registered: boolean) {
    if (registered) {
      const redirectParam = this._redirect
        ? `?redirect=${encodeURIComponent(this._redirect)}`
        : '';
      // redirectTo 替换登录页：返回键不再回到已登录状态的登录页。
      wx.redirectTo({ url: `/pages/onboarding/onboarding${redirectParam}` });
      return;
    }
    if (this._redirect) {
      wx.reLaunch({ url: this._redirect });
      return;
    }
    wx.switchTab({ url: '/pages/coach/coach' });
  },

  // --- 通用 ---

  onSwitchTab(e: WechatMiniprogram.TouchEvent) {
    const tab = e.currentTarget.dataset.tab as LoginTab;
    if (tab === this.data.tab) return;
    if (tab === 'phone' && !PHONE_LOGIN_AVAILABLE) {
      this.setData({ errorMsg: '手机号登录暂未开放，请使用邮箱登录' });
      return;
    }
    this.setData({ tab, errorMsg: '', focusField: '' });
  },

  onFieldFocus(e: WechatMiniprogram.TouchEvent) {
    this.setData({ focusField: e.currentTarget.dataset.field as FocusField });
  },

  onFieldBlur() {
    this.setData({ focusField: '' });
  },

  // --- 邮箱登录 ---

  onEmailInput(e: WechatMiniprogram.Input) {
    this.setData({ email: e.detail.value, errorMsg: '' });
  },

  onPasswordInput(e: WechatMiniprogram.Input) {
    this.setData({ password: e.detail.value, errorMsg: '' });
  },

  onTogglePassword() {
    this.setData({ showPassword: !this.data.showPassword });
  },

  onForgotPasswordTap() {
    // 忘记密码页 /register 恢复流程暂未上线（小程序内无对应路由）
    wx.showToast({ title: '暂未开放，请联系客服', icon: 'none' });
  },

  // --- 手机号登录 ---

  onPhoneInput(e: WechatMiniprogram.Input) {
    this.setData({ phone: e.detail.value, errorMsg: '' });
  },

  onCodeInput(e: WechatMiniprogram.Input) {
    this.setData({ code: e.detail.value, errorMsg: '' });
  },

  async onGetCode() {
    const { phone, codeCountdown, loading } = this.data;
    if (codeCountdown > 0 || loading) return;

    if (!PHONE_LOGIN_AVAILABLE) {
      this.setData({ errorMsg: '手机号登录暂未开放，请使用邮箱登录' });
      return;
    }

    if (!PHONE_RE.test(phone)) {
      this.setData({ errorMsg: '请输入正确的手机号' });
      return;
    }

    // 发送失败不启动倒计时（服务端 60 秒冷却 / 日上限的中文提示展示在错误区）
    this.setData({ loading: true, errorMsg: '' });
    try {
      await sendBindPhoneCode(phone);
      this.startCodeCountdown();
      wx.showToast({ title: '验证码已发送', icon: 'none' });
    } catch (err) {
      console.error(
        '[login] 验证码发送失败，展示给用户的文案：',
        err instanceof Error ? err.message : err,
      );
      this.setData({
        errorMsg: friendlyApiError(err, '发送失败，请重试'),
      });
    } finally {
      this.setData({ loading: false });
    }
  },

  startCodeCountdown() {
    this.setData({ codeCountdown: CODE_RESEND_SECONDS });
    if (codeTimer) clearInterval(codeTimer);
    codeTimer = setInterval(() => {
      const next = this.data.codeCountdown - 1;
      if (next <= 0) {
        if (codeTimer) clearInterval(codeTimer);
        codeTimer = null;
        this.setData({ codeCountdown: 0 });
        return;
      }
      this.setData({ codeCountdown: next });
    }, 1000);
  },

  // --- 提交 ---

  async onLoginTap() {
    const { tab, loading, agreed } = this.data;
    if (loading) return;

    // 未主动勾选协议不允许登录（审核要求：由用户自主阅读后选择是否同意）
    if (!agreed) {
      this.setData({ errorMsg: '请先阅读并勾选同意《用户协议》和《隐私政策》' });
      return;
    }

    if (tab === 'email') {
      await this.submitEmail();
      return;
    }
    await this.submitPhone();
  },

  async submitEmail() {
    const email = this.data.email.trim();
    const password = this.data.password;

    if (!email) {
      this.setData({ errorMsg: '请输入邮箱' });
      return;
    }
    if (!EMAIL_RE.test(email)) {
      this.setData({ errorMsg: '邮箱格式不正确' });
      return;
    }
    if (!password) {
      this.setData({ errorMsg: '请输入密码' });
      return;
    }

    this.setData({ loading: true, errorMsg: '' });
    console.log(`[login] 点「立即登录」(邮箱 tab) email=${email}`);
    try {
      const pendingInvitation = getPendingInvitation();
      const result = await wechatBindAccount(email, password);
      if (!result.ok) {
        console.warn('[login] 邮箱绑定返回 ok=false（未进入已登录态）');
        return;
      }
      userStore.setUser(result.user);
      if (pendingInvitation) clearPendingInvitation(pendingInvitation.token);
      console.log('[login] 邮箱绑定登录成功');
      wx.showToast({ title: '登录成功', icon: 'success' });
      setTimeout(() => this.navigateAfterLogin(false), 1000);
    } catch (err) {
      console.error(
        '[login] 邮箱绑定登录失败，展示给用户的文案：',
        err instanceof Error ? err.message : err,
      );
      this.setData({
        errorMsg: friendlyApiError(err, '登录失败，请重试'),
      });
    } finally {
      this.setData({ loading: false });
    }
  },

  async submitPhone() {
    if (!PHONE_LOGIN_AVAILABLE) {
      this.setData({ errorMsg: '手机号登录暂未开放，请使用邮箱登录' });
      return;
    }

    const phone = this.data.phone;
    const code = this.data.code;
    console.log(`[login] 点「立即登录」(手机号 tab) phone=${phone} code=${code.length} 位`);
    if (!PHONE_RE.test(phone)) {
      console.warn('[login] 前端校验拦住：手机号格式不对，不会发请求');
      this.setData({ errorMsg: '请输入正确的手机号' });
      return;
    }
    if (!/^\d{6}$/.test(code)) {
      console.warn('[login] 前端校验拦住：验证码不是 6 位，不会发请求');
      this.setData({ errorMsg: '请输入 6 位验证码' });
      return;
    }

    this.setData({ loading: true, errorMsg: '' });
    try {
      const pending = this._fromFriendCard && !this._skipInvitation ? this._pendingInvitation : getPendingInvitation();
      const invitation = !this._skipInvitation && pending && pending.expiresAt > Date.now() ? pending : undefined;
      const result = await wechatBindPhone(phone, code, invitation?.token);
      if (pending) clearPendingInvitation(pending.token);
      if (result.registered && invitation) this._redirect = friendInvitationPath(invitation.code);
      userStore.setUser(result.user);
      console.log(
        `[login] 登录成功 registered=${result.registered}` +
          (result.registered ? ' → 跳手表绑定引导页' : ' → 进首页'),
      );
      wx.showToast({ title: '登录成功', icon: 'success' });
      setTimeout(() => this.navigateAfterLogin(result.registered), 1000);
    } catch (err) {
      // 页面上只会显示映射后的中文（可能把多种失败合并成同一句），
      // 真正的原因看上面 [auth]/[http] 的原始日志。
      console.error('[login] 手机号登录/注册失败，展示给用户的文案：', err instanceof Error ? err.message : err);
      this.setData({
        errorMsg: friendlyApiError(err, '登录失败，请重试'),
      });
    } finally {
      this.setData({ loading: false });
    }
  },

  // --- 法务链接 ---

  onTermsTap() {
    // 正文由 pages/declaration 经公开接口 GET /api/declarations/:doc_type 拉取。
    wx.navigateTo({ url: '/pages/declaration/declaration?doc_type=user_agreement' });
  },

  onPrivacyTap() {
    wx.navigateTo({ url: '/pages/declaration/declaration?doc_type=privacy_policy' });
  },

  onToggleAgreement() {
    this.setData({ agreed: !this.data.agreed, errorMsg: '' });
  },

  // --- 暂不登录（游客模式出口，微信审核：登录可拒绝） ---
  // 统一 switchTab 回教练首页游客态：冷启动 reLaunch 进来时页面栈为空没有可退
  // 页面；从业务页 navigateTo 进来时 switchTab 会一并关闭非 tab 页面，行为一致。
  onSkipTap() {
    wx.switchTab({ url: '/pages/coach/coach' });
  },
});
