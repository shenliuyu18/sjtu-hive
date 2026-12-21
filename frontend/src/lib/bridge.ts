import { mockCall } from './mock';

interface WailsRuntime {
  EventsOn(name: string, callback: (...data: unknown[]) => void): () => void;
  EventsOff(name: string): void;
  WindowMinimise(): void;
  WindowToggleMaximise(): void;
  WindowIsMaximised(): Promise<boolean>;
  Quit(): void;
  OnFileDrop(callback: (x: number, y: number, paths: string[]) => void, useDropTarget: boolean): void;
  OnFileDropOff(): void;
  ClipboardGetText(): Promise<string>;
  ClipboardSetText(text: string): Promise<boolean>;
}

declare global {
  interface Window {
    go?: {
      main?: {
        App?: {
          Call?: (channel: string, argsJSON: string) => Promise<string>;
        };
      };
      app?: {
        App?: {
          Call?: (channel: string, argsJSON: string) => Promise<string>;
        };
      };
    };
    runtime?: WailsRuntime;
  }
}

// ---------------------------------------------------------------------------
// 错误模型：后端目前只回 message 字符串，这里在前端统一分类成错误码，
// 调用方用 isAuthError() 判断「登录失效」，不要再各自做字符串匹配。
// message 原样保留，既有 toast 文案不受影响。
// ---------------------------------------------------------------------------

export type BridgeErrorCode =
  | 'auth-expired'
  | 'timeout'
  | 'backend-unavailable'
  | 'login-in-progress'
  | 'backend-error';

export class BridgeError extends Error {
  readonly code: BridgeErrorCode;
  readonly channel: string;

  constructor(code: BridgeErrorCode, channel: string, message: string) {
    super(message);
    this.name = 'BridgeError';
    this.code = code;
    this.channel = channel;
  }
}

const AUTH_EXPIRED_PATTERN =
  /登录(已)?失效|会话(已)?(失效|过期)|登录(已)?过期|未登录|请先登录|需要重新登录|重新登录后|AUTH_EXPIRED|UNAUTHORIZED|unauthorized|unauthenticated|not logged in|session (has )?expired|HTTP\s*401|\b401\b/i;

export function isAuthError(error: unknown): boolean {
  if (error instanceof BridgeError) return error.code === 'auth-expired';
  const message = error instanceof Error ? error.message : String(error ?? '');
  return AUTH_EXPIRED_PATTERN.test(message);
}

export function errorMessage(error: unknown, fallback: string): string {
  return error instanceof Error && error.message ? error.message : fallback;
}

function classify(channel: string, message: string): BridgeError {
  return new BridgeError(
    AUTH_EXPIRED_PATTERN.test(message) ? 'auth-expired' : 'backend-error',
    channel,
    message,
  );
}

type Listener = (...data: unknown[]) => void;
const localListeners = new Map<string, Set<Listener>>();

function localOn(name: string, callback: Listener) {
  const set = localListeners.get(name) ?? new Set<Listener>();
  set.add(callback);
  localListeners.set(name, set);
  return () => {
    set.delete(callback);
  };
}

function backendCall() {
  return window.go?.main?.App?.Call ?? window.go?.app?.App?.Call;
}

export function hasBackend() {
  return Boolean(backendCall());
}

// 原生壳（Wails）注入了 runtime / WailsInvoke，但 Call 绑定缺失时，
// 说明后端没接上，此时绝不能降级 mock 显示假登录；
// 纯浏览器预览（npm run dev / e2e）没有原生壳，mock 是文档化的演示模式。
function inNativeShell() {
  const shell = window as unknown as { WailsInvoke?: unknown; wails?: unknown };
  return Boolean(window.runtime || shell.WailsInvoke || shell.wails);
}

export function isMockMode() {
  return !backendCall() && !inNativeShell();
}

let mockWarned = false;

function normalizeError(error: unknown) {
  const text = error instanceof Error ? error.message : String(error ?? '未知错误');
  return text.replace(/^Error:\s*/, '').replace(/^Error invoking remote method '[^']+':\s*/, '');
}

// 会打开 Edge 登录窗口（或等用户在外部浏览器授权）的通道：同一时刻只允许一个，
// 否则双击/跨页连点会开两个登录窗、互相抢 Cookie 捕获。
const INTERACTIVE_LOGIN_CHANNELS = new Set([
  'campus.login',
  'schoolCalendar.connect',
  'classroom.connect',
  'share.login',
  'cloudPan.login',
  'shuiyuan.startAuth',
]);

// 登录/配置类通道：同通道重复调用直接复用进行中的 Promise，避免重复提交。
const DEDUPED_CHANNELS = new Set([
  ...INTERACTIVE_LOGIN_CHANNELS,
  'share.loginSilent',
  'course.login',
  'campus.importCookies',
  'shuiyuan.bind',
  'canvas.configure',
  'mail.configure',
]);

// 登录成功后广播 auth.restored，App 层据此清掉「登录已失效」横幅。
const LOGIN_CHANNELS = new Set([
  ...INTERACTIVE_LOGIN_CHANNELS,
  'share.loginSilent',
  'course.login',
  'campus.importCookies',
]);

const inFlight = new Map<string, Promise<unknown>>();
let interactiveLoginChannel: string | null = null;

async function invoke<T>(channel: string, args: unknown[]): Promise<T> {
  const binding = backendCall();
  if (!binding) {
    if (inNativeShell()) {
      throw new BridgeError(
        'backend-unavailable',
        channel,
        '本机后端未连接（原生绑定缺失），请重启应用；如反复出现请查看日志。',
      );
    }
    if (!mockWarned) {
      mockWarned = true;
      console.warn('[bridge] 未检测到本机后端，进入浏览器演示模式（mock 数据）。');
    }
    try {
      return await mockCall<T>(channel, args, emitLocal);
    } catch (error) {
      throw classify(channel, normalizeError(error));
    }
  }
  try {
    const raw = await binding(channel, JSON.stringify(args));
    if (!raw) return undefined as T;
    return JSON.parse(raw) as T;
  } catch (error) {
    throw classify(channel, normalizeError(error));
  }
}

export function call<T>(channel: string, ...args: unknown[]): Promise<T> {
  if (DEDUPED_CHANNELS.has(channel)) {
    const existing = inFlight.get(channel);
    if (existing) return existing as Promise<T>;
    if (INTERACTIVE_LOGIN_CHANNELS.has(channel) && interactiveLoginChannel) {
      return Promise.reject(
        new BridgeError(
          'login-in-progress',
          channel,
          '已有登录窗口正在打开，请先完成或关闭它，再重试。',
        ),
      );
    }
  }

  const promise = invoke<T>(channel, args).then(
    (value) => {
      if (LOGIN_CHANNELS.has(channel)) emitLocal('auth.restored', { channel });
      return value;
    },
    (error: unknown) => {
      // 登录通道自身的失败由发起页面提示，不再广播，避免重复弹窗；
      // 数据通道的明确失效（失效/过期/401）统一广播，App 层显示带「去登录」的横幅。
      // 普通「未登录」多是未配置模块的探活结果，不广播，免得首启就弹横幅。
      const message = errorMessage(error, '');
      if (
        !LOGIN_CHANNELS.has(channel) &&
        /失效|过期|AUTH_EXPIRED|UNAUTHORIZED|unauthorized|unauthenticated|session (has )?expired|HTTP\s*401|\b401\b/i.test(
          message,
        )
      ) {
        emitLocal('auth.expired', { channel, message: errorMessage(error, '登录已失效') });
      }
      throw error;
    },
  );

  if (DEDUPED_CHANNELS.has(channel)) {
    inFlight.set(channel, promise);
    if (INTERACTIVE_LOGIN_CHANNELS.has(channel)) interactiveLoginChannel = channel;
    const settle = () => {
      if (inFlight.get(channel) === promise) inFlight.delete(channel);
      if (interactiveLoginChannel === channel) interactiveLoginChannel = null;
    };
    void promise.then(settle, settle);
  }
  return promise;
}

// 显式超时：只给本应快速返回的调用用（如初始化读设置）。
// 不做全局默认超时——同步、下载、文件选择、登录等待都合法地可能跑很久，
// 一刀切超时会把它们误杀；超时后后端调用本身仍在跑，只是前端不再等。
export function callWithTimeout<T>(
  channel: string,
  timeoutMs: number,
  ...args: unknown[]
): Promise<T> {
  let timer = 0;
  const timeout = new Promise<never>((_resolve, reject) => {
    timer = window.setTimeout(() => {
      reject(
        new BridgeError('timeout', channel, `请求超时（${Math.round(timeoutMs / 1000)} 秒未响应）：${channel}`),
      );
    }, timeoutMs);
  });
  return Promise.race([call<T>(channel, ...args), timeout]).finally(() => {
    window.clearTimeout(timer);
  });
}

export function on(name: string, callback: Listener) {
  // 本地事件（auth.expired 等前端广播）与后端 runtime 事件同名订阅：
  // 只订 runtime 会收不到本地广播，只订本地会收不到后端事件。
  const offLocal = localOn(name, callback);
  const offRuntime = window.runtime?.EventsOn ? window.runtime.EventsOn(name, callback) : null;
  return () => {
    offLocal();
    offRuntime?.();
  };
}

export function emitLocal(name: string, ...data: unknown[]) {
  for (const listener of localListeners.get(name) ?? []) listener(...data);
}

export function minimizeWindow() {
  window.runtime?.WindowMinimise?.();
}

export function toggleMaximizeWindow() {
  window.runtime?.WindowToggleMaximise?.();
}

export async function isWindowMaximised() {
  if (!window.runtime?.WindowIsMaximised) return false;
  try {
    return await window.runtime.WindowIsMaximised();
  } catch {
    return false;
  }
}

// The ✕ button asks the backend, which either hides to the tray or really quits
// according to the user's 关闭行为 setting.
export async function quitApp(): Promise<'tray' | 'quit'> {
  try {
    return await call<'tray' | 'quit'>('app.windowClose');
  } catch {
    window.runtime?.Quit?.();
    return 'quit';
  }
}

export function registerFileDrop(callback: (paths: string[]) => void) {
  if (!window.runtime?.OnFileDrop) return () => {};
  window.runtime.OnFileDrop((_x, _y, paths) => callback(paths), false);
  return () => window.runtime?.OnFileDropOff?.();
}

export async function copyText(text: string) {
  if (window.runtime?.ClipboardSetText) {
    await window.runtime.ClipboardSetText(text);
    return;
  }
  await navigator.clipboard.writeText(text);
}

export async function readClipboard() {
  if (window.runtime?.ClipboardGetText) {
    return window.runtime.ClipboardGetText();
  }
  return navigator.clipboard.readText();
}
