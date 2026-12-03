import type { ApiErrorResponse } from '../types/api';
import { API_BASE_URL, AUTH_BASE_URL, CLIENT_ID, REQUEST_TIMEOUT, STORAGE_KEYS } from '../constants/config';

interface RequestOptions<T = unknown> {
  url: string;
  method?: 'GET' | 'POST' | 'PUT' | 'PATCH' | 'DELETE';
  data?: T;
  header?: Record<string, string>;
  auth?: boolean;
  redirectOnSessionExpiry?: boolean;
  timeout?: number;
  privateBody?: boolean;
}

interface RequestResult<T> {
  data: T;
  statusCode: number;
  header: Record<string, string>;
}

interface WxRequestResponse {
  data: unknown;
  statusCode: number;
  header: Record<string, string>;
  errMsg?: string;
}

// 请求日志的敏感字段脱敏：只记长度，够判断「有没有带上」而不把密码/验证码原文
// 写进控制台。phone 等排障必需的字段保留原值。
const REDACT_KEYS = [
  'password',
  'code',
  'access_token',
  'refresh_token',
  'subject_token',
  'invitation_token',
  'token',
];

function redact(data: unknown): unknown {
  if (!data || typeof data !== 'object') return data;
  const out: Record<string, unknown> = { ...(data as Record<string, unknown>) };
  for (const key of REDACT_KEYS) {
    if (out[key] != null) out[key] = `<${String(out[key]).length} chars>`;
  }
  return out;
}

// wx.request 在当前模拟器/基础库环境只返回 RequestTask（不返回 Promise），
// 直接 `await wx.request(...)` 拿到的是 RequestTask 对象（没有 statusCode/data）。
// 这里用 success/fail 回调显式包一层 Promise，保证所有环境都能拿到响应。
//
// 所有 HTTP 都经过这里，所以请求日志也集中打在这一层：非 2xx 时打完整响应体。
// 页面上的中文错误文案是兜底映射后的结果（见 services/auth.ts 的
// BIND_ERROR_MESSAGES），真实 error code / message 只在响应体里 —— 排障先看这里。
function wxRequest(options: RequestOptions): Promise<WxRequestResponse> {
  const method = options.method || 'GET';

  console.log(`[http] → ${method} ${options.url}`, options.privateBody ? undefined : redact(options.data));

  return new Promise((resolve, reject) => {
    wx.request({
      url: options.url,
      method: options.method,
      data: options.data,
      header: options.header,
      timeout: options.timeout,
      success: (res) => {
        const r = res as unknown as WxRequestResponse;
        if (r.statusCode >= 200 && r.statusCode < 300) {
          console.log(`[http] ← ${r.statusCode} ${method} ${options.url}`);
        } else {
          console.error(`[http] ← ${r.statusCode} ${method} ${options.url}`, r.data);
        }
        resolve(r);
      },
      // fail 是网络层失败（域名没配、超时、DNS），没有 statusCode，errMsg 才是线索
      fail: (err) => {
        console.error(`[http] ✗ ${method} ${options.url}`, err);
        reject(err);
      },
    } as WechatMiniprogram.RequestOption);
  });
}

// 正在进行中的 token 刷新 promise（防止并发刷新）
let refreshPromise: Promise<string> | null = null;
export let requestSessionVersion = 0;
let pendingRecovery: symbol | undefined;

export function beginRequestSession(): void {
  requestSessionVersion++;
  refreshPromise = null;
}

export function clearSessionCredentials(preserveRecovery = false): void {
  beginRequestSession();
  if (!preserveRecovery) pendingRecovery = undefined;
  wx.removeStorageSync(STORAGE_KEYS.TOKEN);
  wx.removeStorageSync(STORAGE_KEYS.REFRESH_TOKEN);
  wx.removeStorageSync(STORAGE_KEYS.TOKEN_EXPIRES_AT);
  wx.removeStorageSync(STORAGE_KEYS.USER_INFO);
}

export function sessionChangedError(): ApiError {
  return new ApiError(401, { detail: 'Session changed', code: 'session_changed' });
}

// 会话失效兜底：清本地 token，先试一次微信免密登录（token 失效/refresh 失败
// 不等于微信解绑——用户多半还绑着，重走 wx.login() 就能无感换回 JWT，不该把人
// 甩到登录页重做一遍手机号验证码），恢复不了才 reLaunch 登录页。
// 请求一旦跨过退出或切号边界，晚到的 401 不得启动会话恢复。
// ponytail: 每个 app 生命周期只免密恢复一次。若新换来的 token 又被拒（时钟偏移 /
// audience 配错一类），无上限重试会变成 reLaunch 死循环；一次失败就退回登录页。
let recoveredOnce = false;

export function handleSessionExpired(): void {
  // Clearing synchronously means the other 401s for this session see no token.
  if (!wx.getStorageSync(STORAGE_KEYS.TOKEN)) return;
  console.warn('[auth] 会话失效：清掉本地会话');
  const app = getApp<IAppOption>();
  if (app?.clearUserSession) app.clearUserSession();
  else clearSessionCredentials();
  const recover = app?.recoverSession;
  if (!recover || recoveredOnce) {
    redirectToLogin();
    return;
  }

  const recovery = Symbol();
  pendingRecovery = recovery;
  const recoveryVersion = requestSessionVersion;
  recoveredOnce = true;
  console.log('[auth] 会话失效 → 尝试微信免密恢复');
  const finish = (ok: boolean): void => {
    if (pendingRecovery !== recovery) return;
    pendingRecovery = undefined;
    const hasToken = Boolean(wx.getStorageSync(STORAGE_KEYS.TOKEN));
    if (!ok && requestSessionVersion !== recoveryVersion && hasToken) return;
    if (ok && hasToken) {
      console.log('[auth] 免密恢复成功 → 重进首页');
      wx.reLaunch({ url: '/pages/index/index' });
    } else {
      console.log('[auth] 免密恢复失败（未绑定 / 网络）→ 登录页');
      redirectToLogin();
    }
  };
  recover().then(finish, () => finish(false));
}

function redirectToLogin(): void {
  // 带当前页做回跳（登录成功后 reLaunch 回来，修 401 丢上下文）；已在登录页
  // （登录请求自身 401）就不带，避免回跳指到登录页自己。
  let url = '/pages/login/login';
  const pages = getCurrentPages();
  const current = pages[pages.length - 1];
  if (current && current.route !== 'pages/login/login') {
    const query = Object.entries(current.options || {})
      .filter(([, v]) => v !== undefined)
      .map(([k, v]) => `${k}=${encodeURIComponent(String(v))}`)
      .join('&');
    const target = `/${current.route}${query ? `?${query}` : ''}`;
    url += `?redirect=${encodeURIComponent(target)}`;
  }
  // navigateTo 保留返回栈：返回键/登录页「暂不登录」都能离开登录流程（审核合规，
  // 不把用户困在登录页）；跳过后由各 tab 页游客态接管。栈满等 fail 兜底 reLaunch。
  wx.navigateTo({
    url,
    fail: () => wx.reLaunch({ url }),
  });
}

export async function getToken(): Promise<string | undefined> {
  const res = wx.getStorageSync(STORAGE_KEYS.TOKEN);
  return res || undefined;
}

export async function refreshToken(): Promise<string> {
  if (refreshPromise) return refreshPromise;

  const sessionVersion = requestSessionVersion;
  const promise = (async () => {
    const refreshToken = wx.getStorageSync(STORAGE_KEYS.REFRESH_TOKEN);
    if (!refreshToken) throw new ApiError(401, { detail: 'Missing refresh token', code: 'session_expired' });
    const res = await wxRequest({
      url: `${AUTH_BASE_URL}/api/auth/refresh`,
      method: 'POST',
      data: { refresh_token: refreshToken },
      header: {
        'Content-Type': 'application/json',
        'X-Client-Id': CLIENT_ID,
      },
      timeout: REQUEST_TIMEOUT,
    });
    if (sessionVersion !== requestSessionVersion) throw sessionChangedError();
    if (res.statusCode !== 200) {
      if ([400, 401, 403].includes(res.statusCode)) {
        throw new ApiError(401, { detail: 'Refresh token rejected', code: 'session_expired' });
      }
      throw new ApiError(res.statusCode, (res.data as ApiErrorResponse) || { detail: 'Token refresh failed' });
    }

    const { access_token, refresh_token, expires_in } = res.data as {
      access_token: string;
      refresh_token: string;
      expires_in: number;
    };
    wx.setStorageSync(STORAGE_KEYS.TOKEN, access_token);
    wx.setStorageSync(STORAGE_KEYS.REFRESH_TOKEN, refresh_token);
    wx.setStorageSync(STORAGE_KEYS.TOKEN_EXPIRES_AT, Math.floor(Date.now() / 1000) + expires_in);
    return access_token;
  })();
  refreshPromise = promise;
  try {
    return await promise;
  } finally {
    if (refreshPromise === promise) refreshPromise = null;
  }
}

export class ApiError extends Error {
  public statusCode: number;
  public code?: string;
  public detail: string;
  /** 原始错误响应体（含 detail/code/error/message 之外的业务扩展字段，如核销
   * 403 not_staff 回显的请求者 openid —— #866/#869，页面要展示+复制它）。 */
  public body: Record<string, unknown>;

  constructor(statusCode: number, body: ApiErrorResponse) {
    // STRIDE 数据面错误体为 {detail, code}；auth-service 错误体为 {error, message}。
    super(body.message || body.detail || `Request failed with status ${statusCode}`);
    this.name = 'ApiError';
    this.statusCode = statusCode;
    this.code = body.code || body.error;
    this.detail = body.detail || body.message || '';
    this.body = body as Record<string, unknown>;
  }
}

export async function request<TResponse, TData = unknown>(
  options: RequestOptions<TData>,
): Promise<TResponse> {
  const {
    url,
    method = 'GET',
    data,
    header = {},
    auth = true,
    redirectOnSessionExpiry = true,
    timeout = REQUEST_TIMEOUT,
    privateBody,
  } = options;

  const sessionVersion = requestSessionVersion;
  const fullUrl = url.startsWith('http') ? url : `${API_BASE_URL}${url}`;
  const headers: Record<string, string> = {
    'Content-Type': 'application/json',
    'X-Client-Id': CLIENT_ID,
    ...header,
  };

  if (auth) {
    const token = await getToken();
    if (sessionVersion !== requestSessionVersion) throw sessionChangedError();
    if (token) {
      headers.Authorization = `Bearer ${token}`;
    }
  }

  const execute = async (): Promise<TResponse> => {
    const res = await wxRequest({
      url: fullUrl,
      method,
      data,
      header: headers,
      timeout,
      privateBody,
    });

    if (auth && sessionVersion !== requestSessionVersion) throw sessionChangedError();
    const result = res as unknown as RequestResult<TResponse | ApiErrorResponse>;

    // 成功（2xx）
    if (result.statusCode >= 200 && result.statusCode < 300) {
      return result.data as TResponse;
    }

    // 401：尝试刷新 token 后重试一次
    if (result.statusCode === 401 && auth) {
      try {
        headers.Authorization = `Bearer ${await refreshToken()}`;
      } catch (err) {
        if (sessionVersion !== requestSessionVersion) throw sessionChangedError();
        if (!redirectOnSessionExpiry && (!(err instanceof ApiError) || err.statusCode !== 401)) throw err;
        if (redirectOnSessionExpiry) handleSessionExpired();
        throw new ApiError(401, { detail: 'Session expired', code: 'session_expired' });
      }
      if (sessionVersion !== requestSessionVersion) throw sessionChangedError();

      const retryRes = await wxRequest({
        url: fullUrl,
        method,
        data,
        header: headers,
        timeout,
        privateBody,
      });

      if (sessionVersion !== requestSessionVersion) throw sessionChangedError();
      const retryResult = retryRes as unknown as RequestResult<TResponse>;
      if (retryResult.statusCode >= 200 && retryResult.statusCode < 300) {
        return retryResult.data;
      }
      if (retryResult.statusCode === 401 && redirectOnSessionExpiry) handleSessionExpired();
      throw new ApiError(
        retryResult.statusCode,
        (retryResult.data as ApiErrorResponse) || { detail: 'Unauthorized' },
      );
    }

    // 其他错误
    throw new ApiError(
      result.statusCode,
      (result.data as ApiErrorResponse) || { detail: 'Request failed' },
    );
  };

  return execute();
}

// 便捷方法
export const http = {
  get: <T>(url: string, options?: Omit<RequestOptions, 'url' | 'method'>) =>
    request<T>({ url, method: 'GET', ...options }),

  post: <T, D = unknown>(url: string, data?: D, options?: Omit<RequestOptions<D>, 'url' | 'method' | 'data'>) =>
    request<T, D>({ url, method: 'POST', data, ...options }),

  put: <T, D = unknown>(url: string, data?: D, options?: Omit<RequestOptions<D>, 'url' | 'method' | 'data'>) =>
    request<T, D>({ url, method: 'PUT', data, ...options }),

  patch: <T, D = unknown>(url: string, data?: D, options?: Omit<RequestOptions<D>, 'url' | 'method' | 'data'>) =>
    request<T, D>({ url, method: 'PATCH', data, ...options }),

  delete: <T>(url: string, options?: Omit<RequestOptions, 'url' | 'method'>) =>
    request<T>({ url, method: 'DELETE', ...options }),
};
