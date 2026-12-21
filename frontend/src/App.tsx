import { GraduationCap } from 'lucide-react';
import { lazy, Suspense, useEffect, useRef, useState } from 'react';
import { Toaster, toast } from 'sonner';
import { CommandPalette } from '@/components/CommandPalette';
import { ErrorBoundary } from '@/components/ErrorBoundary';
import { Onboarding } from '@/components/Onboarding';
import { Sidebar } from '@/components/Sidebar';
import { TitleBar } from '@/components/TitleBar';
import { WindowResizeEdges } from '@/components/WindowResizeEdges';
import { TooltipProvider } from '@/components/ui/Controls';
import { Spinner } from '@/components/ui/Misc';
import { Dashboard } from '@/pages/Dashboard';
import { useApp } from '@/stores/app';
import { useSettings } from '@/stores/settings';
import { useNotifications } from '@/stores/notifications';
import { call, isMockMode, on } from '@/lib/bridge';

// 首屏只加载概览；其余页面按需分包，避免启动时解析全部依赖。
const CanvasPage = lazy(() => import('@/pages/CanvasPage').then((m) => ({ default: m.CanvasPage })));
const MailPage = lazy(() => import('@/pages/MailPage').then((m) => ({ default: m.MailPage })));
const TimetablePage = lazy(() => import('@/pages/TimetablePage').then((m) => ({ default: m.TimetablePage })));
const ServicesPage = lazy(() => import('@/pages/ServicesPage').then((m) => ({ default: m.ServicesPage })));
const TodoPage = lazy(() => import('@/pages/TodoPage').then((m) => ({ default: m.TodoPage })));
const ClassroomPage = lazy(() => import('@/pages/ClassroomPage').then((m) => ({ default: m.ClassroomPage })));
const ShuiyuanPage = lazy(() => import('@/pages/ShuiyuanPage').then((m) => ({ default: m.ShuiyuanPage })));
const CourseCommunityPage = lazy(() =>
  import('@/pages/CourseCommunityPage').then((m) => ({ default: m.CourseCommunityPage })),
);
const SharePage = lazy(() => import('@/pages/SharePage').then((m) => ({ default: m.SharePage })));
const CloudPanPage = lazy(() => import('@/pages/CloudPanPage').then((m) => ({ default: m.CloudPanPage })));
const WorkspacePage = lazy(() => import('@/pages/WorkspacePage').then((m) => ({ default: m.WorkspacePage })));
const NotificationsPage = lazy(() =>
  import('@/pages/NotificationsPage').then((m) => ({ default: m.NotificationsPage })),
);
const Settings = lazy(() => import('@/pages/Settings').then((m) => ({ default: m.Settings })));

function Splash() {
  return (
    <div className="flex h-full flex-col items-center justify-center gap-4 bg-bg">
      <div className="grid size-12 place-items-center rounded-2xl bg-accent text-white shadow-[0_8px_30px_rgba(37,99,235,.28)]">
        <GraduationCap className="size-6" />
      </div>
      <div className="flex items-center gap-2 text-xs text-ink-3">
        <Spinner /> 正在启动 SJTU…
      </div>
    </div>
  );
}

function pageFor(view: ReturnType<typeof useApp.getState>['view']) {
  switch (view) {
    case 'dashboard':
      return <Dashboard />;
    case 'settings':
      return <Settings />;
    case 'canvas':
      return <CanvasPage />;
    case 'mail':
      return <MailPage />;
    case 'timetable':
      return <TimetablePage />;
    case 'services':
      return <ServicesPage />;
    case 'classroom':
      return <ClassroomPage />;
    case 'shuiyuan':
      return <ShuiyuanPage />;
    case 'course':
      return <CourseCommunityPage />;
    case 'share':
      return <SharePage />;
    case 'cloudpan':
      return <CloudPanPage />;
    case 'todo':
      return <TodoPage />;
    case 'workspace':
      return <WorkspacePage />;
    case 'notifications':
      return <NotificationsPage />;
    default:
      return <Dashboard />;
  }
}

export default function App() {
  const ready = useApp((state) => state.ready);
  const view = useApp((state) => state.view);
  const loaded = useSettings((state) => state.loaded);
  const servicesTestEnabled = useSettings((state) => state.state.servicesTestEnabled);
  const isMac = useSettings((state) => state.info?.platform === 'darwin');
  const error = useSettings((state) => state.error);
  const unreadNotifications = useNotifications((state) => state.unread);
  const [authNotice, setAuthNotice] = useState<string | null>(null);
  const [retryingSettings, setRetryingSettings] = useState(false);
  const lastAuthNoticeAt = useRef(0);

  // 登录失效统一提示：bridge 广播 auth.expired，这里显示带「去登录」的横幅；
  // 任一登录通道成功后广播 auth.restored，横幅自动消失。
  useEffect(() => {
    const offExpired = on('auth.expired', (payload) => {
      const now = Date.now();
      if (now - lastAuthNoticeAt.current < 15_000) return;
      lastAuthNoticeAt.current = now;
      const message =
        payload && typeof payload === 'object' && 'message' in payload
          ? String((payload as { message?: unknown }).message ?? '')
          : '';
      setAuthNotice(message || '登录已失效，请重新登录后重试。');
    });
    const offRestored = on('auth.restored', () => setAuthNotice(null));
    return () => {
      offExpired();
      offRestored();
    };
  }, []);

  const retrySettings = async () => {
    if (retryingSettings) return;
    setRetryingSettings(true);
    try {
      await useSettings.getState().load(true);
      const settings = useSettings.getState();
      if (!settings.error) {
        useApp.setState({
          sidebarCollapsed: settings.state.sidebarCollapsed,
          onboardingOpen: !settings.state.onboardingCompleted,
        });
        toast.success('设置已重新读取');
      }
    } finally {
      setRetryingSettings(false);
    }
  };

  useEffect(() => {
    void useApp.getState().init();
    useNotifications.getState().init();
    void call('app.frontendReady').catch(() => {});
    document.title = 'SJTU Hive';
    const timer = window.setTimeout(() => {
      void call<{ available: boolean; latest?: string }>('update.check')
        .then((info) => {
          if (info?.available) {
            toast.info(`发现新版本 ${info.latest ?? ''}`, {
              description: '可在 设置 → 关于 中下载并安装。',
              duration: 8000,
            });
          }
        })
        .catch(() => undefined);
    }, 5000);
    return () => window.clearTimeout(timer);
  }, []);

  useEffect(() => {
    if (loaded && view === 'services' && (!servicesTestEnabled || isMac)) {
      useApp.getState().navigate('dashboard');
    }
  }, [loaded, servicesTestEnabled, isMac, view]);

  useEffect(() => {
    const onKeyDown = (event: KeyboardEvent) => {
      const target = event.target as HTMLElement | null;
      const typing =
        target?.tagName === 'INPUT' ||
        target?.tagName === 'TEXTAREA' ||
        target?.isContentEditable;
      if ((event.ctrlKey || event.metaKey) && event.key.toLowerCase() === 'k') {
        event.preventDefault();
        useApp.getState().setCommandOpen(true);
        return;
      }
      if ((event.ctrlKey || event.metaKey) && event.key === ',') {
        event.preventDefault();
        useApp.getState().navigate('settings');
        return;
      }
      if ((event.ctrlKey || event.metaKey) && event.key.toLowerCase() === 'b' && !typing) {
        event.preventDefault();
        useApp.getState().toggleSidebar();
        return;
      }
      if (event.key === 'Escape' && useApp.getState().commandOpen) {
        useApp.getState().setCommandOpen(false);
      }
      if ((event.ctrlKey || event.metaKey) && !typing) {
        const index = Number(event.key);
        if (index >= 1 && index <= 8) {
          const order: ReturnType<typeof useApp.getState>['view'][] = [
            'dashboard',
            'canvas',
            'mail',
            'timetable',
            'classroom',
            'shuiyuan',
            'todo',
            'workspace',
          ];
          const next = order[index - 1];
          if (next) {
            event.preventDefault();
            useApp.getState().navigate(next);
          }
        }
      }
    };
    window.addEventListener('keydown', onKeyDown);
    return () => window.removeEventListener('keydown', onKeyDown);
  }, []);

  if (!ready || !loaded) return <Splash />;

  return (
    <TooltipProvider>
      <ErrorBoundary>
        <div className="flex h-full flex-col bg-bg text-ink">
          <TitleBar />
          <div className="flex min-h-0 flex-1">
            <Sidebar badges={{ notifications: unreadNotifications }} />
            <main className="relative min-w-0 flex-1 overflow-hidden bg-bg">
              {isMockMode() ? (
                <div className="mx-4 mt-4 rounded-lg border border-warning/30 bg-warning/10 px-4 py-2 text-xs text-warning">
                  浏览器演示模式：以下为 mock 演示数据，未连接本机后端，登录状态不代表真实账号。
                </div>
              ) : null}
              {authNotice ? (
                <div className="mx-4 mt-4 flex items-center justify-between gap-3 rounded-lg border border-warning/30 bg-warning/10 px-4 py-3 text-xs text-warning">
                  <span>登录已失效，请重新登录后重试。{authNotice}</span>
                  <span className="flex shrink-0 gap-2">
                    <button
                      type="button"
                      onClick={() => {
                        setAuthNotice(null);
                        useApp.getState().navigate('settings', { settingsSection: 'accounts' });
                      }}
                      className="rounded-md border border-warning/40 px-2 py-1 font-medium hover:bg-warning/10"
                    >
                      去登录
                    </button>
                    <button
                      type="button"
                      onClick={() => setAuthNotice(null)}
                      className="rounded-md border border-warning/40 px-2 py-1 font-medium hover:bg-warning/10"
                    >
                      关闭
                    </button>
                  </span>
                </div>
              ) : null}
              {error ? (
                <div className="m-4 flex items-center justify-between gap-3 rounded-lg border border-danger/30 bg-danger/10 px-4 py-3 text-xs text-danger">
                  <span>{error}</span>
                  <span className="flex shrink-0 gap-2">
                    <button
                      type="button"
                      onClick={() => void retrySettings()}
                      disabled={retryingSettings}
                      className="rounded-md border border-danger/40 px-2 py-1 font-medium hover:bg-danger/10 disabled:opacity-50"
                    >
                      {retryingSettings ? '正在重试…' : '重试读取设置'}
                    </button>
                    <button
                      type="button"
                      onClick={() => window.location.reload()}
                      className="rounded-md border border-danger/40 px-2 py-1 font-medium hover:bg-danger/10"
                    >
                      重新加载
                    </button>
                  </span>
                </div>
              ) : null}
              <div key={view} className="h-full">
                <Suspense
                  fallback={
                    <div className="flex h-full items-center justify-center gap-2 text-xs text-ink-3">
                      <Spinner /> 正在加载页面…
                    </div>
                  }
                >
                  {pageFor(view)}
                </Suspense>
              </div>
            </main>
          </div>
          <CommandPalette />
          <Onboarding />
          {isMac ? null : <WindowResizeEdges />}
          <Toaster
            position="bottom-right"
            theme="system"
            richColors
            closeButton
            toastOptions={{ className: 'selectable' }}
          />
        </div>
      </ErrorBoundary>
    </TooltipProvider>
  );
}
