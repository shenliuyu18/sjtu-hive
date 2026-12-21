import { create } from 'zustand';
import { call, callWithTimeout } from '@/lib/bridge';
import type { AppInfo, SettingsState } from '@/lib/types';
import { defaultSettings } from '@/lib/mock';

const preferences = [
  'theme',
  'fontScale',
  'zoom',
  'openAtLogin',
  'campusNotifications',
  'taskNotifications',
  'servicesTestEnabled',
  'navHidden',
  'onboardingCompleted',
  'consentVersion',
  'videoDownloadDir',
  'mailPollMinutes',
  'autoSyncMinutes',
  'updateManifestUrl',
  'closeAction',
  'sidebarCollapsed',
  'lastView',
] as const;

type Preferences = Pick<SettingsState, (typeof preferences)[number]>;

function applyAppearance(state: SettingsState) {
  const root = document.documentElement;
  const media = window.matchMedia('(prefers-color-scheme: dark)');
  const dark = state.theme === 'dark' || (state.theme === 'system' && media.matches);
  root.classList.toggle('dark', dark);
  root.classList.toggle('light', !dark);
  root.style.fontSize = `${(state.fontBasePx * state.fontScale) / 100}px`;
  root.style.zoom = String(state.zoom);
}

interface SettingsStore {
  loaded: boolean;
  state: SettingsState;
  info: AppInfo | null;
  error: string | null;
  load: (force?: boolean) => Promise<void>;
  set: <K extends keyof Preferences>(key: K, value: SettingsState[K]) => Promise<void>;
  setMany: (values: Partial<Preferences>) => Promise<void>;
  patchLocal: (values: Partial<SettingsState>) => void;
}

// hydrated 只在真正读到后端设置后置位；loaded 表示「可以进界面」
// （初始化超时/失败时也会置位）。两者分开，失败后 load() 才能重试，
// 不会像旧逻辑那样被 loaded 闩锁挡住永不重试。
let hydrated = false;
let loadInFlight: Promise<void> | null = null;
let mediaListenerBound = false;

export const useSettings = create<SettingsStore>((set, get) => ({
  loaded: false,
  state: { ...defaultSettings },
  info: null,
  error: null,
  load: (force = false) => {
    if (hydrated && !force) return Promise.resolve();
    if (loadInFlight) return loadInFlight;
    loadInFlight = (async () => {
      try {
        const [state, info] = await Promise.all([
          callWithTimeout<SettingsState>('settings.state', 20_000),
          callWithTimeout<AppInfo>('app.info', 20_000),
        ]);
        hydrated = true;
        set({ state, info, loaded: true, error: null });
        applyAppearance(state);
        if (!mediaListenerBound) {
          mediaListenerBound = true;
          window
            .matchMedia('(prefers-color-scheme: dark)')
            .addEventListener('change', () => applyAppearance(useSettings.getState().state));
        }
      } catch (error) {
        // 失败也进界面（默认值），但 hydrated 保持 false，横幅「重试」可再次 load。
        set({ error: error instanceof Error ? error.message : String(error), loaded: true });
      } finally {
        loadInFlight = null;
      }
    })();
    return loadInFlight;
  },
  set: async (key, value) => {
    const optimistic = { ...get().state, [key]: value } as SettingsState;
    set({ state: optimistic });
    applyAppearance(optimistic);
    try {
      const state = await call<SettingsState>('settings.set', key, value);
      set({ state, error: null });
      applyAppearance(state);
    } catch (error) {
      set({ error: error instanceof Error ? error.message : String(error) });
      throw error;
    }
  },
  setMany: async (values) => {
    const optimistic = { ...get().state, ...values } as SettingsState;
    set({ state: optimistic });
    applyAppearance(optimistic);
    try {
      const state = await call<SettingsState>('settings.setMany', values);
      set({ state, error: null });
      applyAppearance(state);
    } catch (error) {
      set({ error: error instanceof Error ? error.message : String(error) });
      throw error;
    }
  },
  patchLocal: (values) => set({ state: { ...get().state, ...values } }),
}));
