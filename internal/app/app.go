package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	wruntime "github.com/wailsapp/wails/v2/pkg/runtime"
)

type AppInfo struct {
	Version      string `json:"version"`
	Name         string `json:"name"`
	Platform     string `json:"platform"`
	Arch         string `json:"arch"`
	GoVersion    string `json:"goVersion"`
	WailsVersion string `json:"wailsVersion"`
	DataDir      string `json:"dataDir"`
	CacheDir     string `json:"cacheDir"`
	LogDir       string `json:"logDir"`
	DownloadsDir string `json:"downloadsDir"`
	ResourceBase string `json:"resourceBase"`
	StartedAt    string `json:"startedAt"`
}

type App struct {
	ctx    context.Context
	cancel context.CancelFunc
	// ready 在 Startup 结束后关闭。Wails 的 OnStartup 跑在 goroutine 里，
	// WebView 可能先加载并调用绑定方法，这里让这些调用等到路由注册完再执行。
	ready chan struct{}
	// 前端挂载信号：用于启动看门狗判断 WebView 是否真的把页面跑起来了。
	frontendMounted  chan struct{}
	mountedOnce      sync.Once
	paths            Paths
	db               *sql.DB
	logger           *slog.Logger
	closeLog         func()
	secrets          *SecretStore
	settings         *Settings
	media            *MediaServer
	router           *Router
	campus           *CampusSession
	timetable        *Timetable
	todo             *Todo
	workspace        *Workspace
	canvas           *Canvas
	mail             *Mail
	classroom        *Classroom
	shuiyuan         *Shuiyuan
	schoolCalendar   *SchoolCalendar
	portalMessages   *PortalMessages
	portalServices   *PortalServices
	cloudPan         *CloudPan
	course           *CourseCommunity
	share            *Share
	exams            *Exams
	search           *Search
	notifications    *Notifications
	update           *Update
	tray             *Tray
	quitRequested    atomic.Bool
	restartRequested atomic.Bool
	trayHintShown    atomic.Bool
	startErr         error
	started          time.Time
}

func NewApp() *App {
	return &App{started: time.Now(), ready: make(chan struct{})}
}

func (a *App) Startup(ctx context.Context) {
	defer close(a.ready)
	a.ctx = ctx
	a.ctx, a.cancel = context.WithCancel(ctx)
	a.frontendMounted = make(chan struct{})
	paths, err := LoadPaths()
	if err != nil {
		a.startErr = fmt.Errorf("初始化数据目录失败：%w", err)
		slog.Error("load paths", "error", err)
		return
	}
	a.paths = paths
	logger, closeLog, err := SetupLogging(paths.LogDir)
	if err != nil {
		a.startErr = fmt.Errorf("初始化日志失败：%w", err)
		return
	}
	a.logger = logger
	a.closeLog = closeLog
	restored, restoreErr := restoreLocalBackup(paths, false, logger)
	if restoreErr != nil {
		logger.Warn("restore local backup failed", "error", restoreErr)
	}
	db, err := OpenStore(filepath.Join(paths.DataDir, "sjtu.db"))
	if err != nil {
		a.startErr = fmt.Errorf("打开本地数据库失败：%w", err)
		logger.Error("open store", "error", err)
		return
	}
	a.db = db
	if restored {
		logger.Info("restored local backup")
	}
	secrets, err := NewSecretStore(paths.SecretsDir)
	if err != nil {
		a.startErr = fmt.Errorf("初始化凭据存储失败：%w", err)
		return
	}
	a.secrets = secrets
	a.router = NewRouter()
	settings, err := NewSettings(db, a.emit)
	if err != nil {
		a.startErr = fmt.Errorf("读取设置失败：%w", err)
		return
	}
	a.settings = settings
	migrateAutostartName()
	settings.ApplySystemState()
	settings.Register(a.router)
	media, err := NewMediaServer()
	if err != nil {
		a.startErr = fmt.Errorf("启动资源服务失败：%w", err)
		return
	}
	a.media = media
	a.campus = NewCampusSession(a.secrets, a.emit, a.logger)
	a.timetable = NewTimetable(db, a.emit)
	a.todo = NewTodo(db, a.emit)
	a.registerCore()
	a.applyInitialWindowSize()
	go func() {
		time.Sleep(500 * time.Millisecond)
		a.applyInitialWindowSize()
	}()
	a.campus.Register(a.router)
	a.timetable.Register(a.router)
	a.todo.Register(a.router)
	a.registerServices()
	a.startLocalBackupLoop()
	a.startSchoolCalendarLoop()
	a.startPortalMessageLoop()
	a.startExamLoop()
	a.startTray()
	a.logger.Info("app started", "version", Version, "data", paths.DataDir, "resource", media.BaseURL())
	a.startFrontendWatchdog()
}

// startFrontendWatchdog 处理开机自启时的偶发白屏：
// WebView2 在登录初期偶尔起不来，页面永远停在内嵌 HTML 之前，前端也就无从自我兜底。
// 这里等不到 frontendMounted 就重载一次窗口，最多三次；正常启动时它会在 200ms 内返回。
func (a *App) startFrontendWatchdog() {
	if a.ctx == nil || a.frontendMounted == nil {
		return
	}
	go func() {
		delays := []time.Duration{15 * time.Second, 20 * time.Second, 25 * time.Second}
		for index, delay := range delays {
			select {
			case <-a.frontendMounted:
				return
			case <-a.ctx.Done():
				return
			case <-time.After(delay):
				if a.logger != nil {
					a.logger.Warn("frontend not mounted, reloading window", "attempt", index+1)
				}
				wruntime.WindowReload(a.ctx)
			}
		}
		if a.logger != nil {
			a.logger.Error("frontend still not mounted after reloads; 请检查 WebView2 运行时")
		}
	}()
}

func (a *App) startTray() {
	executable, err := os.Executable()
	if err != nil {
		a.logger.Warn("resolve executable failed", "error", err)
		return
	}
	tray, err := NewTray(executable, AppName, a.logger, a.ShowMainWindow, a.QuitApp)
	if err != nil {
		a.logger.Warn("system tray unavailable", "error", err)
		return
	}
	a.tray = tray
	a.logger.Info("system tray ready")
}

// ShowMainWindow restores the window after it was hidden to the tray.
func (a *App) ShowMainWindow() {
	if a.ctx == nil {
		return
	}
	wruntime.WindowUnminimise(a.ctx)
	wruntime.WindowShow(a.ctx)
}

// QuitApp exits even when the close button is configured to hide to the tray.
func (a *App) QuitApp() {
	a.quitRequested.Store(true)
	wruntime.Quit(a.ctx)
}

// PreventClose implements Wails' OnBeforeClose hook.
func (a *App) PreventClose() bool {
	if a.quitRequested.Load() {
		return false
	}
	if a.settings.State().CloseAction != "tray" {
		return false
	}
	// 没有系统托盘（例如 macOS 当前版本）时隐藏窗口将无法恢复，直接按退出处理。
	if a.tray == nil {
		return false
	}
	if a.ctx == nil {
		return false
	}
	wruntime.WindowHide(a.ctx)
	if a.tray != nil && !a.trayHintShown.Swap(true) {
		_ = systemToast(AppName+" 已在后台运行", "点击系统托盘 / 菜单栏图标恢复窗口，右键或菜单可退出。")
	}
	return true
}

func (a *App) startCanvasBackground() {
	go func() {
		run := func() {
			if !a.canvas.Connected() {
				return
			}
			ctx, cancel := context.WithTimeout(context.Background(), 12*time.Minute)
			_, err := a.canvas.SyncCourses(ctx)
			cancel()
			if err != nil && a.logger != nil {
				a.logger.Warn("background canvas sync", "error", err)
			}
			_, _ = a.todo.Refresh()
		}
		run()
		for {
			minutes := a.settings.GetInt("autoSyncMinutes", 30)
			if minutes < 5 {
				minutes = 5
			}
			select {
			case <-a.ctx.Done():
				return
			case <-time.After(time.Duration(minutes) * time.Minute):
				run()
			}
		}
	}()
}

func (a *App) registerServices() {
	a.workspace = NewWorkspace(a.db, a.paths, a.media, a.emit)
	a.workspace.Register(a.router)
	_ = a.workspace.EnsureDefaultProject()
	a.canvas = NewCanvas(a.db, a.paths, a.secrets, a.media, a.campus, a.emit)
	a.canvas.Register(a.router)
	a.mail = NewMail(a.db, a.paths, a.secrets, a.media, a.emit)
	a.mail.Register(a.router)
	a.mail.CleanupTrash(30)
	a.mail.StartBackground(a.ctx, func() time.Duration {
		minutes := a.settings.GetInt("mailPollMinutes", 5)
		if minutes < 1 {
			minutes = 5
		}
		return time.Duration(minutes) * time.Minute
	})
	a.classroom = NewClassroom(a.db, a.campus, a.media, a.emit)
	a.classroom.Register(a.router)
	a.shuiyuan = NewShuiyuan(a.secrets, a.media, a.campus, a.emit)
	a.shuiyuan.Register(a.router)
	a.schoolCalendar = NewSchoolCalendar(a.db, a.campus, a.emit)
	a.schoolCalendar.Register(a.router)
	a.search = NewSearch(a.db)
	a.search.Register(a.router)
	a.notifications = NewNotifications(a.db, a.settings, a.shuiyuan, a.logger, a.emit)
	a.notifications.SetToaster(systemToast)
	a.portalMessages = NewPortalMessages(a.db, a.campus, a.notifications, a.schoolCalendar.Account, a.emit)
	a.portalMessages.Register(a.router)
	a.portalServices = NewPortalServices(a.campus, a.paths, a.logger, a.emit)
	a.portalServices.Register(a.router)
	a.cloudPan = NewCloudPan(a.db, a.secrets, a.campus, a.media, a.emit)
	a.cloudPan.Register(a.router)
	a.cloudPan.appCtx = a.ctx
	a.cloudPan.StartTransfers(a.ctx)
	a.course = NewCourseCommunity(a.secrets)
	a.course.Register(a.router)
	a.share = NewShare(a.secrets, a.campus)
	a.share.Register(a.router)
	a.router.Handle("share.save", func(args []json.RawMessage) (any, error) {
		id, err := DecodeArg[int64](args, 0)
		if err != nil {
			return nil, err
		}
		name, _, _ := DecodeOptionalArg[string](args, 1)
		name = sanitizeFilename(name, fmt.Sprintf("传承交大资料-%d", id))
		options := wruntime.SaveDialogOptions{
			Title:            "下载传承交大资料",
			DefaultFilename:  name,
			DefaultDirectory: a.paths.DownloadsDir,
		}
		if ext := strings.ToLower(filepath.Ext(name)); ext != "" {
			options.Filters = []wruntime.FileFilter{{
				DisplayName: strings.ToUpper(strings.TrimPrefix(ext, ".")) + " 文件 (*" + ext + ")",
				Pattern:     "*" + ext,
			}}
		}
		target, err := wruntime.SaveFileDialog(a.ctx, options)
		if err != nil {
			return nil, err
		}
		if target == "" {
			return map[string]any{"saved": false}, nil
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		defer cancel()
		if err := a.share.SaveTo(ctx, id, target); err != nil {
			return nil, err
		}
		return map[string]any{"saved": true, "path": target}, nil
	})
	a.router.Handle("share.preview", func(args []json.RawMessage) (any, error) {
		id, err := DecodeArg[int64](args, 0)
		if err != nil {
			return nil, err
		}
		name, _, _ := DecodeOptionalArg[string](args, 1)
		name = sanitizeFilename(name, fmt.Sprintf("传承交大资料-%d", id))
		dir := filepath.Join(a.paths.CacheDir, "share")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, err
		}
		target := filepath.Join(dir, fmt.Sprintf("%d-%s", id, name))
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		defer cancel()
		if err := a.share.SaveTo(ctx, id, target); err != nil {
			return nil, err
		}
		info, err := os.Stat(target)
		if err != nil {
			return nil, err
		}
		return documentFromLocalFile(a.media, target, name, "", info.Size())
	})
	a.exams = NewExams(a.db, a.campus, a.notifications, a.logger, a.emit)
	a.exams.Register(a.router)
	a.notifications.Register(a.router)
	a.notifications.StartBackground(a.ctx)
	a.update = NewUpdate(a.settings, a.paths, a.emit)
	a.update.Register(a.router)
	a.router.Handle("app.exportBackup", func([]json.RawMessage) (any, error) {
		return a.ExportBackup()
	})
	a.router.Handle("app.exportBackupEncrypted", func(args []json.RawMessage) (any, error) {
		passphrase, _, _ := DecodeOptionalArg[string](args, 0)
		return a.ExportBackupEncrypted(passphrase)
	})
	a.router.Handle("app.chooseBackup", func(args []json.RawMessage) (any, error) {
		encrypted, _, _ := DecodeOptionalArg[bool](args, 0)
		return a.ChooseBackup(encrypted)
	})
	a.router.Handle("app.importBackup", func(args []json.RawMessage) (any, error) {
		source, err := DecodeArg[string](args, 0)
		if err != nil {
			return nil, err
		}
		passphrase, _, _ := DecodeOptionalArg[string](args, 1)
		encrypted, _, _ := DecodeOptionalArg[bool](args, 2)
		return a.ImportBackup(source, passphrase, encrypted)
	})
	a.router.Handle("app.restart", func([]json.RawMessage) (any, error) {
		a.restartRequested.Store(true)
		a.QuitApp()
		return true, nil
	})
	a.registerWebDAV(a.router)
	a.startCanvasBackground()
	a.router.Handle("classroom.exportTranscript", func(args []json.RawMessage) (any, error) {
		videoID, err := DecodeArg[int64](args, 0)
		if err != nil {
			return nil, err
		}
		title, _, _ := DecodeOptionalArg[string](args, 1)
		filename := sanitizeFilename(title, fmt.Sprintf("课堂视频-%d", videoID)) + ".txt"
		target, err := wruntime.SaveFileDialog(a.ctx, wruntime.SaveDialogOptions{
			Title:            "导出课堂文稿",
			DefaultFilename:  filename,
			DefaultDirectory: a.paths.DownloadsDir,
			Filters:          []wruntime.FileFilter{{DisplayName: "文本文件 (*.txt)", Pattern: "*.txt"}},
		})
		if err != nil {
			return nil, err
		}
		if target == "" {
			return map[string]any{"saved": false}, nil
		}
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		ok, err := a.classroom.ExportTranscript(ctx, videoID, title, target)
		if err != nil {
			return nil, err
		}
		return map[string]any{"saved": ok, "path": target}, nil
	})
	a.router.Handle("classroom.download", func(args []json.RawMessage) (any, error) {
		videoID, err := DecodeArg[int64](args, 0)
		if err != nil {
			return nil, err
		}
		view, err := DecodeArg[int](args, 1)
		if err != nil {
			return nil, err
		}
		name, _, _ := DecodeOptionalArg[string](args, 2)
		directory := strings.TrimSpace(a.settings.GetString("videoDownloadDir", ""))
		if directory == "" {
			directory = a.paths.DownloadsDir
		}
		suggested := videoFileName(name, view)
		target, err := wruntime.SaveFileDialog(a.ctx, wruntime.SaveDialogOptions{
			Title:            "下载课堂视频",
			DefaultFilename:  suggested,
			DefaultDirectory: directory,
			Filters:          []wruntime.FileFilter{{DisplayName: "MP4 视频 (*.mp4)", Pattern: "*.mp4"}},
		})
		if err != nil {
			return nil, err
		}
		if target == "" {
			return map[string]any{"started": false}, nil
		}
		id, err := a.classroom.StartDownload(videoID, view, suggested, target)
		if err != nil {
			return nil, err
		}
		return map[string]any{"started": true, "id": id}, nil
	})
	a.router.Handle("classroom.getDownloadDirectory", func([]json.RawMessage) (any, error) {
		return a.settings.GetString("videoDownloadDir", ""), nil
	})
	a.router.Handle("classroom.chooseDownloadDirectory", func([]json.RawMessage) (any, error) {
		current := strings.TrimSpace(a.settings.GetString("videoDownloadDir", ""))
		selected, err := wruntime.OpenDirectoryDialog(a.ctx, wruntime.OpenDialogOptions{
			Title:            "选择课堂视频保存位置",
			DefaultDirectory: current,
		})
		if err != nil {
			return nil, err
		}
		if selected == "" {
			return current, nil
		}
		if err := a.settings.Set("videoDownloadDir", selected); err != nil {
			return nil, err
		}
		return selected, nil
	})
	a.router.Handle("canvas.openLink", func(args []json.RawMessage) (any, error) {
		raw, err := DecodeArg[string](args, 0)
		if err != nil {
			return nil, err
		}
		if err := validateExternalURL(raw); err != nil {
			return nil, err
		}
		wruntime.BrowserOpenURL(a.ctx, raw)
		return true, nil
	})

	a.router.Handle("workspace.addProject", func([]json.RawMessage) (any, error) {
		selected, err := wruntime.OpenDirectoryDialog(a.ctx, wruntime.OpenDialogOptions{
			Title:            "选择项目文件夹",
			DefaultDirectory: a.paths.DownloadsDir,
		})
		if err != nil {
			return nil, err
		}
		if selected == "" {
			return nil, nil
		}
		return a.workspace.RegisterProject(selected, "")
	})
	a.router.Handle("workspace.openProjectDirectory", func(args []json.RawMessage) (any, error) {
		id, err := DecodeArg[string](args, 0)
		if err != nil {
			return nil, err
		}
		target, _, _ := DecodeOptionalArg[string](args, 1)
		project, err := a.workspace.Project(id)
		if err != nil {
			return nil, err
		}
		if target == "vscode" {
			command := exec.Command("code", project.Path)
			hideConsoleWindow(command)
			return true, command.Start()
		}
		return true, openDirectory(project.Path)
	})
	a.router.Handle("workspace.openFile", func(args []json.RawMessage) (any, error) {
		pathValue, err := DecodeArg[string](args, 0)
		if err != nil {
			return nil, err
		}
		if _, err := os.Stat(pathValue); err != nil {
			return nil, fmt.Errorf("文件不存在")
		}
		return true, openTarget(pathValue)
	})
	a.router.Handle("workspace.showInFolder", func(args []json.RawMessage) (any, error) {
		pathValue, err := DecodeArg[string](args, 0)
		if err != nil {
			return nil, err
		}
		info, err := os.Stat(pathValue)
		if err != nil {
			return nil, fmt.Errorf("路径不存在")
		}
		if info.IsDir() {
			return true, openDirectory(pathValue)
		}
		return true, revealTarget(pathValue)
	})
}

func (a *App) Shutdown(context.Context) {
	// Persist any debounced campus save before anything snapshots or
	// closes, so a login finished just before quitting survives.
	if a.campus != nil {
		if err := a.campus.Flush(); err != nil && a.logger != nil {
			a.logger.Warn("flush campus session on shutdown", "error", err)
		}
	}
	if a.tray != nil {
		a.tray.Close()
	}
	if a.cancel != nil {
		a.cancel()
	}
	a.snapshotLocalBackup()
	if a.workspace != nil {
		a.workspace.CloseTerminals()
	}
	if a.media != nil {
		a.media.Stop()
	}
	if a.db != nil {
		_ = a.db.Close()
	}
	if a.closeLog != nil {
		a.closeLog()
	}
	if a.restartRequested.Load() {
		a.relaunch()
	}
}

// relaunch starts a fresh process after the data directory has been released,
// so a restored database is opened by the new instance instead of this one.
func (a *App) relaunch() {
	executable, err := os.Executable()
	if err != nil {
		return
	}
	command := exec.Command(executable)
	command.Dir = filepath.Dir(executable)
	hideConsoleWindow(command)
	_ = command.Start()
}

func (a *App) emit(name string, data any) {
	if a.ctx == nil {
		return
	}
	wruntime.EventsEmit(a.ctx, name, data)
}

func (a *App) Call(channel, argsJSON string) (string, error) {
	if a.ready != nil {
		select {
		case <-a.ready:
		case <-time.After(30 * time.Second):
			return "", errors.New("应用初始化超时，请重启应用")
		}
	}
	if a.startErr != nil {
		return "", a.startErr
	}
	if a.router == nil {
		return "", errors.New("应用尚未初始化完成")
	}
	args := make([]json.RawMessage, 0)
	if strings.TrimSpace(argsJSON) != "" && argsJSON != "null" {
		if err := json.Unmarshal([]byte(argsJSON), &args); err != nil {
			return "", fmt.Errorf("参数格式错误：%w", err)
		}
	}
	result, err := a.router.Dispatch(channel, args)
	if err != nil {
		if a.logger != nil {
			a.logger.Warn("channel failed", "channel", channel, "error", err)
		}
		return "", err
	}
	encoded, err := json.Marshal(result)
	if err != nil {
		return "", err
	}
	return string(encoded), nil
}

func (a *App) registerCore() {
	a.router.Handle("app.frontendReady", func([]json.RawMessage) (any, error) {
		if a.logger != nil {
			a.logger.Info("frontend ready")
		}
		return true, nil
	})
	// 渲染层能在启动画面阶段调用它，用来区分「WebView 没起来」和「初始化卡住」。
	a.router.Handle("app.frontendMounted", func([]json.RawMessage) (any, error) {
		if a.logger != nil {
			a.logger.Info("frontend mounted")
		}
		a.mountedOnce.Do(func() {
			if a.frontendMounted != nil {
				close(a.frontendMounted)
			}
		})
		return true, nil
	})
	a.router.Handle("app.info", func([]json.RawMessage) (any, error) {
		return AppInfo{
			Version:      Version,
			Name:         AppName,
			Platform:     goruntime.GOOS,
			Arch:         goruntime.GOARCH,
			GoVersion:    goruntime.Version(),
			WailsVersion: "v2.16.0",
			DataDir:      a.paths.DataDir,
			CacheDir:     a.paths.CacheDir,
			LogDir:       a.paths.LogDir,
			DownloadsDir: a.paths.DownloadsDir,
			ResourceBase: a.media.BaseURL(),
			StartedAt:    a.started.Format(time.RFC3339),
		}, nil
	})
	a.router.Handle("app.openExternal", func(args []json.RawMessage) (any, error) {
		raw, err := DecodeArg[string](args, 0)
		if err != nil {
			return nil, err
		}
		if err := validateExternalURL(raw); err != nil {
			return nil, err
		}
		wruntime.BrowserOpenURL(a.ctx, raw)
		return true, nil
	})
	a.router.Handle("app.openPath", func(args []json.RawMessage) (any, error) {
		pathValue, err := DecodeArg[string](args, 0)
		if err != nil {
			return nil, err
		}
		if _, err := os.Stat(pathValue); err != nil {
			return nil, fmt.Errorf("路径不存在")
		}
		if info, err := os.Stat(pathValue); err == nil && info.IsDir() {
			return true, openDirectory(pathValue)
		}
		return true, openTarget(pathValue)
	})
	a.router.Handle("app.showInFolder", func(args []json.RawMessage) (any, error) {
		pathValue, err := DecodeArg[string](args, 0)
		if err != nil {
			return nil, err
		}
		info, err := os.Stat(pathValue)
		if err != nil {
			return nil, fmt.Errorf("路径不存在")
		}
		if info.IsDir() {
			return true, openDirectory(pathValue)
		}
		return true, revealTarget(pathValue)
	})
	a.router.Handle("app.chooseDirectory", func(args []json.RawMessage) (any, error) {
		title, _, _ := DecodeOptionalArg[string](args, 0)
		options := wruntime.OpenDialogOptions{Title: title}
		if options.Title == "" {
			options.Title = "选择文件夹"
		}
		return wruntime.OpenDirectoryDialog(a.ctx, options)
	})
	a.router.Handle("app.chooseFiles", func(args []json.RawMessage) (any, error) {
		title, _, _ := DecodeOptionalArg[string](args, 0)
		options := wruntime.OpenDialogOptions{Title: title, DefaultFilename: ""}
		if options.Title == "" {
			options.Title = "选择文件"
		}
		return wruntime.OpenFileDialog(a.ctx, options)
	})
	a.router.Handle("app.chooseSaveFile", func(args []json.RawMessage) (any, error) {
		input, _, err := DecodeOptionalArg[map[string]string](args, 0)
		if err != nil {
			return nil, err
		}
		options := wruntime.SaveDialogOptions{
			Title:            input["title"],
			DefaultFilename:  input["filename"],
			DefaultDirectory: input["directory"],
		}
		if options.Title == "" {
			options.Title = "保存文件"
		}
		return wruntime.SaveFileDialog(a.ctx, options)
	})
	a.router.Handle("app.openLogs", func([]json.RawMessage) (any, error) {
		return true, openDirectory(a.paths.LogDir)
	})
	a.router.Handle("app.openData", func([]json.RawMessage) (any, error) {
		return true, openDirectory(a.paths.DataDir)
	})
	a.router.Handle("app.quit", func([]json.RawMessage) (any, error) {
		a.QuitApp()
		return true, nil
	})
	a.router.Handle("app.windowClose", func([]json.RawMessage) (any, error) {
		if a.PreventClose() {
			return "tray", nil
		}
		a.quitRequested.Store(true)
		wruntime.Quit(a.ctx)
		return "quit", nil
	})
	a.router.Handle("app.testNotification", func([]json.RawMessage) (any, error) {
		if err := systemToast("SJTU 通知测试", "看到这条说明系统通知已接通"); err != nil {
			a.logger.Warn("test notification failed", "error", err)
			return false, err
		}
		return true, nil
	})
	a.router.Handle("app.cacheSize", func([]json.RawMessage) (any, error) {
		return directorySize(a.paths.CacheDir), nil
	})
	a.router.Handle("app.clearCache", func([]json.RawMessage) (any, error) {
		freed, err := clearDirectory(a.paths.CacheDir)
		return map[string]any{"freed": freed}, err
	})
	a.router.Handle("app.openAtLogin", func([]json.RawMessage) (any, error) {
		value, err := openAtLoginValue()
		return value, err
	})
}

func validateExternalURL(raw string) error {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || parsed.Host == "" {
		return fmt.Errorf("链接格式无效")
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return fmt.Errorf("只允许打开 http/https 链接")
	}
	return nil
}

func directorySize(root string) int64 {
	var total int64
	_ = filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
		if err != nil || entry == nil || entry.IsDir() {
			return nil
		}
		if info, err := entry.Info(); err == nil {
			total += info.Size()
		}
		return nil
	})
	return total
}

func clearDirectory(root string) (int64, error) {
	freed := directorySize(root)
	entries, err := os.ReadDir(root)
	if err != nil {
		return 0, err
	}
	for _, entry := range entries {
		if err := os.RemoveAll(filepath.Join(root, entry.Name())); err != nil {
			return freed, err
		}
	}
	return freed, nil
}
