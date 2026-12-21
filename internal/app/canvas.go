package app

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

var ErrCanvasAuth = errors.New("Canvas 登录已失效，请在设置中重新登录 jAccount 或更新 Canvas Token")

var errCanvasBadContent = errors.New("Canvas 返回了网页而不是文件，登录可能已失效，请重新登录后再试")

type CanvasCourse struct {
	ID       int64   `json:"id"`
	Name     string  `json:"name"`
	Term     string  `json:"term"`
	Code     string  `json:"code"`
	SyncedAt *string `json:"syncedAt"`
	Error    *string `json:"error"`
	Archived bool    `json:"archived"`
}

type CanvasItem struct {
	ID       string         `json:"id"`
	ParentID *string        `json:"parentId"`
	CourseID int64          `json:"courseId"`
	Name     string         `json:"name"`
	Kind     string         `json:"kind"`
	SourceID *string        `json:"sourceId"`
	DueAt    *string        `json:"dueAt,omitempty"`
	Position int            `json:"position"`
	Data     map[string]any `json:"data,omitempty"`
}

type CanvasState struct {
	Connected bool           `json:"connected"`
	Token     bool           `json:"token"`
	SyncedAt  *string        `json:"syncedAt"`
	Courses   []CanvasCourse `json:"courses"`
	Items     []CanvasItem   `json:"items"`
}

type CachedCourseFile struct {
	Path  string `json:"path"`
	Title string `json:"title"`
}

type Canvas struct {
	db        *sql.DB
	paths     Paths
	secrets   *SecretStore
	media     *MediaServer
	campus    *CampusSession
	emit      func(string, any)
	tokenMu   sync.Mutex
	token     string
	tokenRead bool
	campusMu  sync.Mutex
	campusCli *canvasClient
	// buildMu singleflights campus SSO client construction and 401-driven
	// rebuilds, so concurrent requests share one rebuilt session.
	buildMu  sync.Mutex
	seq      atomic.Uint64
	syncMu   sync.Mutex
	download sync.Map
}

func NewCanvas(db *sql.DB, paths Paths, secrets *SecretStore, media *MediaServer, campus *CampusSession, emit func(string, any)) *Canvas {
	return &Canvas{db: db, paths: paths, secrets: secrets, media: media, campus: campus, emit: emit}
}

func canvasAPIBase() string {
	if value := strings.TrimSpace(os.Getenv("SJTU_CANVAS_BASE")); value != "" {
		return strings.TrimSuffix(value, "/")
	}
	return "https://oc.sjtu.edu.cn/api/v1"
}

func canvasOrigin() string {
	return strings.TrimSuffix(canvasAPIBase(), "/api/v1")
}

func (c *Canvas) loadToken() string {
	c.tokenMu.Lock()
	defer c.tokenMu.Unlock()
	if c.tokenRead {
		return c.token
	}
	c.tokenRead = true
	data, ok, err := c.secrets.LoadRaw("canvas-token")
	if err == nil && ok {
		c.token = strings.TrimSpace(string(data))
	}
	return c.token
}

func (c *Canvas) saveToken(token string) error {
	if err := c.secrets.SaveRaw("canvas-token", []byte(strings.TrimSpace(token))); err != nil {
		return err
	}
	c.tokenMu.Lock()
	c.token = strings.TrimSpace(token)
	c.tokenRead = true
	c.tokenMu.Unlock()
	return nil
}

func (c *Canvas) clearToken() {
	_ = c.secrets.Delete("canvas-token")
	c.tokenMu.Lock()
	c.token = ""
	c.tokenRead = true
	c.tokenMu.Unlock()
}

func (c *Canvas) Connected() bool {
	return c.loadToken() != "" || (c.campus != nil && c.campus.Connected())
}

type canvasClient struct {
	base   string
	origin string

	// mu guards http/token/campusGen/seq so a 401-driven rebuild can swap
	// the session underneath concurrent in-flight requests; each request
	// snapshots them at start and retries once if they changed.
	mu        sync.RWMutex
	token     string
	http      *http.Client
	campusGen uint64
	seq       uint64
	owner     *Canvas
}

func (client *canvasClient) snapshot() (*http.Client, string, uint64) {
	client.mu.RLock()
	defer client.mu.RUnlock()
	return client.http, client.token, client.seq
}

func (client *canvasClient) jar() http.CookieJar {
	httpClient, _, _ := client.snapshot()
	if httpClient == nil {
		return nil
	}
	return httpClient.Jar
}

func (c *Canvas) cachedCampusClient() *canvasClient {
	c.campusMu.Lock()
	defer c.campusMu.Unlock()
	if c.campusCli == nil {
		return nil
	}
	// A campus identity change (logout / account switch / restore)
	// invalidates the snapshot this client was built from.
	if c.campus != nil && c.campusCli.campusGen != c.campus.Generation() {
		c.campusCli = nil
		return nil
	}
	return c.campusCli
}

func (c *Canvas) client() (*canvasClient, error) {
	if c.campus != nil && c.campus.Connected() {
		if cached := c.cachedCampusClient(); cached != nil {
			return cached, nil
		}
		c.buildMu.Lock()
		if cached := c.cachedCampusClient(); cached != nil {
			c.buildMu.Unlock()
			return cached, nil
		}
		client, err := c.newCampusClient()
		if err == nil {
			c.campusMu.Lock()
			c.campusCli = client
			c.campusMu.Unlock()
			c.buildMu.Unlock()
			return client, nil
		}
		c.buildMu.Unlock()
		if c.loadToken() == "" {
			return nil, err
		}
		// Fall through to the manually configured token.
	}
	token := c.loadToken()
	if token == "" {
		return nil, errors.New("尚未连接 Canvas")
	}
	return &canvasClient{
		base:   canvasAPIBase(),
		origin: canvasOrigin(),
		token:  token,
		http:   &http.Client{Timeout: 60 * time.Second},
	}, nil
}

func (c *Canvas) clearCampusClient() {
	c.campusMu.Lock()
	c.campusCli = nil
	c.campusMu.Unlock()
}

// invalidateCanvasClient 作废当前缓存的 Canvas 客户端，下次 client() 会重新走 SSO。
func (c *Canvas) invalidateCanvasClient(client *canvasClient) {
	c.campusMu.Lock()
	if client == nil || c.campusCli == client {
		c.campusCli = nil
	}
	c.campusMu.Unlock()
}

// refreshAfterAuth rebuilds the campus SSO session after a 401 and swaps it
// into the failing client, so the request can retry once. Concurrent 401s
// singleflight on buildMu; callers whose session was already rebuilt by
// someone else (newer seq) just retry. Token clients cannot refresh.
func (client *canvasClient) refreshAfterAuth(staleSeq uint64) error {
	owner := client.owner
	if owner == nil || owner.campus == nil || !owner.campus.Connected() {
		return ErrCanvasAuth
	}
	owner.buildMu.Lock()
	defer owner.buildMu.Unlock()
	client.mu.RLock()
	currentSeq := client.seq
	client.mu.RUnlock()
	if currentSeq != staleSeq {
		return nil
	}
	if cached := owner.cachedCampusClient(); cached != nil && cached != client {
		_, _, cachedSeq := cached.snapshot()
		if cachedSeq > staleSeq {
			client.adopt(cached)
			return nil
		}
	}
	owner.clearCampusClient()
	fresh, err := owner.newCampusClient()
	if err != nil {
		if owner.loadToken() != "" {
			// Campus SSO is dead but a manual token exists; adopt it.
			client.mu.Lock()
			client.token = owner.loadToken()
			client.http = &http.Client{Timeout: 60 * time.Second}
			client.seq = owner.seq.Add(1)
			client.mu.Unlock()
			return nil
		}
		return err
	}
	owner.campusMu.Lock()
	owner.campusCli = fresh
	owner.campusMu.Unlock()
	client.adopt(fresh)
	return nil
}

func (client *canvasClient) adopt(fresh *canvasClient) {
	httpClient, token, seq := fresh.snapshot()
	client.mu.Lock()
	client.http = httpClient
	client.token = token
	client.seq = seq
	client.campusGen = fresh.campusGen
	client.mu.Unlock()
}

func (c *Canvas) newCampusClient() (*canvasClient, error) {
	started := time.Now()
	campusGen := c.campus.Generation()
	jaccount, _ := url.Parse("https://jaccount.sjtu.edu.cn/")
	ocOrigin, _ := url.Parse(canvasOrigin() + "/")
	jar, _ := cookiejar.New(nil)
	jar.SetCookies(jaccount, c.campus.Cookies(jaccount))
	// 上次 SSO 拿到的 oc 会话可直接续用，省掉 10 秒的回调久等。
	jar.SetCookies(ocOrigin, c.campus.Cookies(ocOrigin))
	httpClient := &http.Client{Jar: jar, Timeout: 60 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	verifyCanvas := func() (int, time.Duration) {
		start := time.Now()
		verify, err := http.NewRequestWithContext(ctx, http.MethodGet, canvasAPIBase()+"/courses?per_page=1", nil)
		if err != nil {
			return 0, 0
		}
		verify.Header.Set("Accept", "application/json")
		canvasXHRHeaders(verify)
		verified, err := httpClient.Do(verify)
		if err != nil {
			return 0, time.Since(start)
		}
		_, _ = io.Copy(io.Discard, io.LimitReader(verified.Body, 1<<20))
		_ = verified.Body.Close()
		return verified.StatusCode, time.Since(start)
	}

	// 先拿上次的 oc 会话直接试；有效就不用走 SSO。
	if len(c.campus.Cookies(ocOrigin)) > 0 {
		if status, elapsed := verifyCanvas(); status == http.StatusOK {
			slog.Info("canvas session reused", "verify", elapsed, "total", time.Since(started))
			return &canvasClient{base: canvasAPIBase(), origin: canvasOrigin(), http: httpClient,
				owner: c, campusGen: campusGen, seq: c.seq.Add(1)}, nil
		}
	}

	// 手动走 SSO：回调一跳本身就要等服务端处理，跳到「/」之后渲染首页还会再等一轮，
	// 所以拿到回调响应里的会话 Cookie 就停，后面的校验直接走接口。
	current := canvasOrigin() + "/login/openid_connect"
	openidElapsed := time.Duration(0)
	for hop := 0; hop < 8; hop++ {
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, current, nil)
		if err != nil {
			return nil, err
		}
		request.Header.Set("User-Agent", "SJTU-Desktop/0.1")
		hopStart := time.Now()
		response, err := httpClient.Do(request)
		if err != nil {
			return nil, err
		}
		_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 1<<20))
		_ = response.Body.Close()
		if hop == 0 {
			openidElapsed = time.Since(hopStart)
		}
		if response.StatusCode != http.StatusOK && (response.StatusCode < 300 || response.StatusCode >= 400) {
			slog.Warn("canvas sso failed", "host", request.URL.Host, "status", response.StatusCode)
			return nil, ErrCanvasAuth
		}
		// 把每一跳种下的 oc Cookie 都收进会话，下次可直接复用。
		if cookies := jar.Cookies(ocOrigin); len(cookies) > 0 {
			c.campus.SetCookies(ocOrigin, cookies)
		}
		location := response.Header.Get("Location")
		if location == "" || response.StatusCode < 300 || response.StatusCode >= 400 {
			break
		}
		next, parseErr := url.Parse(location)
		if parseErr != nil {
			break
		}
		if !next.IsAbs() {
			next = request.URL.ResolveReference(next)
		}
		if next.Host == ocOrigin.Host && next.Path == "/" {
			break
		}
		current = next.String()
	}
	status, elapsed := verifyCanvas()
	slog.Info("canvas sso rebuilt", "openid", openidElapsed, "verify", elapsed,
		"total", time.Since(started), "status", status)
	if status != http.StatusOK {
		return nil, ErrCanvasAuth
	}
	if c.campus.Generation() != campusGen {
		// Identity changed mid-SSO; do not cache the previous account.
		return nil, ErrCanvasAuth
	}
	return &canvasClient{
		base:      canvasAPIBase(),
		origin:    canvasOrigin(),
		http:      httpClient,
		owner:     c,
		campusGen: campusGen,
		seq:       c.seq.Add(1),
	}, nil
}

func (client *canvasClient) applyAuth(request *http.Request) {
	httpClient, token, _ := client.snapshot()
	if token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
		return
	}
	if httpClient != nil && httpClient.Jar != nil {
		for _, cookie := range httpClient.Jar.Cookies(request.URL) {
			request.AddCookie(cookie)
		}
	}
}

// canvasXHRHeaders 给 oc.sjtu.edu.cn 的接口请求打上 XHR 标记。
// 教学 Canvas 的认证中间件会对「已登录但非 XHR」的请求固定等待约 10 秒，
// 安卓端每个请求都带 X-Requested-With 所以是秒开；桌面端此前没带，
// 于是每个接口、每次下载都要多等 10 秒。
func canvasXHRHeaders(request *http.Request) {
	request.Header.Set("User-Agent", "SJTU-Desktop/0.1")
	request.Header.Set("X-Requested-With", "XMLHttpRequest")
}

func (client *canvasClient) authProxyHeaders(rawURL string) http.Header {
	headers := http.Header{}
	headers.Set("User-Agent", "SJTU-Desktop/0.1")
	headers.Set("X-Requested-With", "XMLHttpRequest")
	httpClient, token, _ := client.snapshot()
	if token != "" {
		headers.Set("Authorization", "Bearer "+token)
		return headers
	}
	if httpClient != nil && httpClient.Jar != nil {
		target, err := url.Parse(rawURL)
		if err == nil {
			parts := make([]string, 0)
			for _, cookie := range httpClient.Jar.Cookies(target) {
				parts = append(parts, cookie.Name+"="+cookie.Value)
			}
			if len(parts) > 0 {
				headers.Set("Cookie", strings.Join(parts, "; "))
			}
		}
	}
	return headers
}

var ErrCanvasNotFound = errors.New("Canvas 资源不存在或无权限")

func (client *canvasClient) doGet(rawURL string) ([]byte, http.Header, error) {
	transientRetried := false
	authRefreshed := false
	for attempt := 0; attempt < 4; attempt++ {
		httpClient, _, seq := client.snapshot()
		request, err := http.NewRequest(http.MethodGet, rawURL, nil)
		if err != nil {
			return nil, nil, err
		}
		request.Header.Set("Accept", "application/json")
		canvasXHRHeaders(request)
		client.applyAuth(request)
		response, err := httpClient.Do(request)
		if err != nil {
			if !transientRetried {
				transientRetried = true
				time.Sleep(400 * time.Millisecond)
				continue
			}
			return nil, nil, fmt.Errorf("无法连接 Canvas：%w", err)
		}
		switch {
		case response.StatusCode == http.StatusUnauthorized:
			_ = response.Body.Close()
			slog.Warn("canvas unauthorized", "url", rawURL)
			// Campus-backed clients rebuild the SSO session once and
			// retry, like the download path already did; token clients
			// have nothing to refresh with.
			if !authRefreshed {
				authRefreshed = true
				if refreshErr := client.refreshAfterAuth(seq); refreshErr == nil {
					continue
				}
			}
			return nil, nil, ErrCanvasAuth
		case response.StatusCode == http.StatusForbidden || response.StatusCode == http.StatusNotFound:
			_ = response.Body.Close()
			return nil, nil, ErrCanvasNotFound
		case response.StatusCode == http.StatusTooManyRequests:
			_ = response.Body.Close()
			if !transientRetried {
				transientRetried = true
				time.Sleep(2 * time.Second)
				continue
			}
			return nil, nil, errors.New("Canvas 请求过于频繁，请稍后再试")
		case response.StatusCode >= 500:
			_ = response.Body.Close()
			if !transientRetried {
				transientRetried = true
				time.Sleep(700 * time.Millisecond)
				continue
			}
			return nil, nil, fmt.Errorf("Canvas 服务暂时不可用（HTTP %d）", response.StatusCode)
		case response.StatusCode != http.StatusOK:
			_ = response.Body.Close()
			return nil, nil, fmt.Errorf("Canvas 返回 HTTP %d", response.StatusCode)
		}
		data, err := io.ReadAll(io.LimitReader(response.Body, 64<<20))
		headers := response.Header.Clone()
		_ = response.Body.Close()
		if err != nil {
			return nil, nil, err
		}
		return data, headers, nil
	}
	return nil, nil, errors.New("Canvas 请求失败")
}

func (client *canvasClient) verifyToken() error {
	_, _, err := client.doGet(client.base + "/users/self")
	return err
}

func (client *canvasClient) getOne(path string, query url.Values, target any) error {
	rawURL := client.base + path
	if len(query) > 0 {
		rawURL += "?" + query.Encode()
	}
	data, _, err := client.doGet(rawURL)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, target)
}

func nextLink(header http.Header, current string) string {
	for _, part := range strings.Split(header.Get("Link"), ",") {
		if !strings.Contains(part, `rel="next"`) {
			continue
		}
		start := strings.Index(part, "<")
		end := strings.Index(part, ">")
		if start < 0 || end <= start {
			continue
		}
		value := part[start+1 : end]
		if parsed, err := url.Parse(value); err == nil {
			resolved, err := url.Parse(current)
			if err == nil {
				return resolved.ResolveReference(parsed).String()
			}
		}
		return value
	}
	return ""
}

func (client *canvasClient) getAll(path string, query url.Values) ([]json.RawMessage, error) {
	if query == nil {
		query = url.Values{}
	}
	query.Set("per_page", "50")
	rawURL := client.base + path + "?" + query.Encode()
	result := []json.RawMessage{}
	for page := 0; page < 100; page++ {
		data, headers, err := client.doGet(rawURL)
		if err != nil {
			if !errors.Is(err, ErrCanvasNotFound) && !errors.Is(err, ErrCanvasAuth) {
				slog.Warn("canvas request failed", "path", path, "error", err)
			}
			return nil, err
		}
		var items []json.RawMessage
		if err := json.Unmarshal(data, &items); err != nil {
			return nil, fmt.Errorf("Canvas 返回了无法识别的数据")
		}
		result = append(result, items...)
		next := nextLink(headers, rawURL)
		if next == "" || len(items) == 0 {
			break
		}
		rawURL = next
	}
	return result, nil
}

func (c *Canvas) Configure(ctx context.Context, token string) (CanvasState, error) {
	token = strings.TrimSpace(token)
	if token == "" {
		return CanvasState{}, errors.New("请填写 Canvas Access Token")
	}
	client := &canvasClient{
		base:   canvasAPIBase(),
		origin: canvasOrigin(),
		token:  token,
		http:   &http.Client{Timeout: 30 * time.Second},
	}
	var probe []json.RawMessage
	query := url.Values{"per_page": []string{"1"}}
	rawURL := client.base + "/courses?" + query.Encode()
	data, _, err := client.doGet(rawURL)
	if err != nil {
		if errors.Is(err, ErrCanvasAuth) {
			return CanvasState{}, errors.New("Canvas Token 无效或已过期")
		}
		return CanvasState{}, err
	}
	if err := json.Unmarshal(data, &probe); err != nil {
		return CanvasState{}, errors.New("Canvas 返回了无法识别的数据")
	}
	if err := c.saveToken(token); err != nil {
		return CanvasState{}, err
	}
	c.syncMu.Lock()
	err = c.syncCourseList(ctx, client)
	c.syncMu.Unlock()
	if err != nil {
		return CanvasState{}, err
	}
	go func() {
		background, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
		defer cancel()
		c.syncMu.Lock()
		defer c.syncMu.Unlock()
		_ = c.syncAllDetails(background)
	}()
	return c.State()
}

func (c *Canvas) Disconnect() (CanvasState, error) {
	c.clearToken()
	if _, err := c.db.Exec(`DELETE FROM canvas_sources`); err != nil {
		return CanvasState{}, err
	}
	if _, err := c.db.Exec(`DELETE FROM canvas_courses`); err != nil {
		return CanvasState{}, err
	}
	_, _ = c.db.Exec(`DELETE FROM canvas_cache`)
	state, _ := c.State()
	c.emitState()
	return state, nil
}

func (c *Canvas) SyncCourses(ctx context.Context) (CanvasState, error) {
	client, err := c.client()
	if err != nil {
		return CanvasState{}, err
	}
	c.syncMu.Lock()
	defer c.syncMu.Unlock()
	if err := c.syncCourseList(ctx, client); err != nil {
		return CanvasState{}, err
	}
	if err := c.syncAllDetails(ctx); err != nil && errors.Is(err, ErrCanvasAuth) {
		return CanvasState{}, err
	}
	return c.State()
}

func (c *Canvas) SyncCourse(ctx context.Context, courseID int64) (CanvasState, error) {
	if _, err := c.client(); err != nil {
		return CanvasState{}, err
	}
	c.syncMu.Lock()
	defer c.syncMu.Unlock()
	if err := c.syncCourseDetails(ctx, courseID); err != nil {
		return CanvasState{}, err
	}
	state, _ := c.State()
	c.emitState()
	return state, nil
}

type rawCanvasCourse struct {
	ID         int64  `json:"id"`
	Name       string `json:"name"`
	CourseCode string `json:"course_code"`
	Term       *struct {
		Name string `json:"name"`
	} `json:"term"`
}

func (c *Canvas) syncCourseList(ctx context.Context, client *canvasClient) error {
	items, err := client.getAll("/courses", url.Values{
		"include[]": []string{"term", "enrollments"},
	})
	if err != nil {
		return err
	}
	for _, raw := range items {
		var course rawCanvasCourse
		if err := json.Unmarshal(raw, &course); err != nil || course.ID == 0 {
			continue
		}
		term := "未标注学期"
		if course.Term != nil && strings.TrimSpace(course.Term.Name) != "" {
			term = strings.TrimSpace(course.Term.Name)
		}
		_, err := c.db.Exec(`INSERT INTO canvas_courses (id, name, term, code, archived)
			VALUES (?, ?, ?, ?, 0)
			ON CONFLICT(id) DO UPDATE SET name = excluded.name, term = excluded.term, code = excluded.code`,
			course.ID, course.Name, term, course.CourseCode)
		if err != nil {
			return err
		}
	}
	state, _ := c.State()
	c.emitState()
	_ = state
	return nil
}

func (c *Canvas) syncAllDetails(ctx context.Context) error {
	rows, err := c.db.Query(`SELECT id FROM canvas_courses WHERE archived = 0 ORDER BY id`)
	if err != nil {
		return err
	}
	ids := []int64{}
	for rows.Next() {
		var id int64
		if rows.Scan(&id) == nil {
			ids = append(ids, id)
		}
	}
	_ = rows.Close()
	for _, id := range ids {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}
		if err := c.syncCourseDetails(ctx, id); err != nil {
			if errors.Is(err, ErrCanvasAuth) {
				return err
			}
			_, _ = c.db.Exec(`UPDATE canvas_courses SET error = ? WHERE id = ?`, err.Error(), id)
			continue
		}
		c.emitState()
	}
	if c.emit != nil {
		c.emit("canvas.sync.finished", map[string]any{"syncedAt": Now()})
	}
	return nil
}

type rawCanvasFolder struct {
	ID             int64  `json:"id"`
	Name           string `json:"name"`
	FullName       string `json:"full_name"`
	ParentFolderID *int64 `json:"parent_folder_id"`
}

type rawCanvasFile struct {
	ID          int64  `json:"id"`
	DisplayName string `json:"display_name"`
	Filename    string `json:"filename"`
	ContentType string `json:"content_type"`
	Size        int64  `json:"size"`
	FolderID    int64  `json:"folder_id"`
	UpdatedAt   string `json:"updated_at"`
	URL         string `json:"url"`
}

type rawCanvasModuleItem struct {
	ID          int64  `json:"id"`
	Title       string `json:"title"`
	Type        string `json:"type"`
	ContentID   any    `json:"content_id"`
	PageURL     string `json:"page_url"`
	ExternalURL string `json:"external_url"`
	HTMLURL     string `json:"html_url"`
	URL         string `json:"url"`
	Position    int    `json:"position"`
}

type rawCanvasModule struct {
	ID       int64                 `json:"id"`
	Name     string                `json:"name"`
	Position int                   `json:"position"`
	Items    []rawCanvasModuleItem `json:"items"`
}

type rawCanvasSubmission struct {
	WorkflowState string   `json:"workflow_state"`
	SubmittedAt   *string  `json:"submitted_at"`
	GradedAt      *string  `json:"graded_at"`
	Score         *float64 `json:"score"`
	Attempt       *int     `json:"attempt"`
	Late          bool     `json:"late"`
	Missing       bool     `json:"missing"`
}

type rawCanvasQuiz struct {
	ID              int64    `json:"id"`
	Title           string   `json:"title"`
	Description     string   `json:"description"`
	QuizType        string   `json:"quiz_type"`
	QuestionCount   int      `json:"question_count"`
	PointsPossible  *float64 `json:"points_possible"`
	DueAt           *string  `json:"due_at"`
	LockAt          *string  `json:"lock_at"`
	TimeLimit       *int     `json:"time_limit"`
	AllowedAttempts *int     `json:"allowed_attempts"`
	Published       bool     `json:"published"`
	HTMLURL         string   `json:"html_url"`
}

type rawCanvasAssignment struct {
	ID              int64                `json:"id"`
	Name            string               `json:"name"`
	Description     string               `json:"description"`
	DueAt           *string              `json:"due_at"`
	HTMLURL         string               `json:"html_url"`
	PointsPossible  *float64             `json:"points_possible"`
	Published       bool                 `json:"published"`
	SubmissionTypes []string             `json:"submission_types"`
	Submission      *rawCanvasSubmission `json:"submission"`
}

type rawCanvasPage struct {
	PageID    int64  `json:"page_id"`
	URL       string `json:"url"`
	Title     string `json:"title"`
	UpdatedAt string `json:"updated_at"`
	Body      string `json:"body"`
}

type rawCanvasDiscussion struct {
	ID             int64  `json:"id"`
	Title          string `json:"title"`
	Message        string `json:"message"`
	PostedAt       string `json:"posted_at"`
	HTMLURL        string `json:"html_url"`
	IsAnnouncement bool   `json:"is_announcement"`
}

func toInt64(value any) int64 {
	switch number := value.(type) {
	case float64:
		return int64(number)
	case json.Number:
		result, _ := number.Int64()
		return result
	case string:
		result, _ := strconv.ParseInt(number, 10, 64)
		return result
	case int64:
		return number
	case int:
		return int64(number)
	}
	return 0
}

func canvasSourceID(courseID int64, kind string, id any) string {
	return fmt.Sprintf("c%d:%s:%v", courseID, kind, id)
}

func (c *Canvas) syncCourseDetails(ctx context.Context, courseID int64) error {
	client, err := c.client()
	if err != nil {
		return err
	}
	var courseName string
	_ = c.db.QueryRow(`SELECT name FROM canvas_courses WHERE id = ?`, courseID).Scan(&courseName)
	var foldersData, filesData, modulesData, assignmentsData, pagesData, discussionsData, announcementsData, quizzesData []json.RawMessage
	var foldersErr, filesErr, modulesErr, assignmentsErr, pagesErr, discussionsErr, announcementsErr, quizzesErr error
	// 请求并发发出：每个请求都要过 Canvas 同一段中间件，串行会把等待叠加成多倍。
	var wg sync.WaitGroup
	fetch := func(fn func()) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			fn()
		}()
	}
	fetch(func() { foldersData, foldersErr = client.getAll(fmt.Sprintf("/courses/%d/folders", courseID), nil) })
	fetch(func() { filesData, filesErr = client.getAll(fmt.Sprintf("/courses/%d/files", courseID), nil) })
	fetch(func() {
		modulesData, modulesErr = client.getAll(fmt.Sprintf("/courses/%d/modules", courseID), url.Values{
			"include[]": []string{"items"},
		})
	})
	fetch(func() {
		assignmentsData, assignmentsErr = client.getAll(fmt.Sprintf("/courses/%d/assignments", courseID), url.Values{
			"include[]": []string{"submission"},
		})
	})
	fetch(func() { pagesData, pagesErr = client.getAll(fmt.Sprintf("/courses/%d/pages", courseID), nil) })
	fetch(func() {
		discussionsData, discussionsErr = client.getAll(fmt.Sprintf("/courses/%d/discussion_topics", courseID), nil)
	})
	// 学生视角下 discussion_topics 默认只返回讨论、不含公告；公告要单独带
	// only_announcements=true 才会返回（响应里的 is_announcement 还是空）。
	fetch(func() {
		announcementsData, announcementsErr = client.getAll(fmt.Sprintf("/courses/%d/discussion_topics", courseID), url.Values{
			"only_announcements": []string{"true"},
		})
	})
	fetch(func() { quizzesData, quizzesErr = client.getAll(fmt.Sprintf("/courses/%d/quizzes", courseID), nil) })
	wg.Wait()

	authFailures := 0
	trackAuth := func(err error) {
		if err != nil && errors.Is(err, ErrCanvasAuth) {
			authFailures++
		}
	}
	trackAuth(foldersErr)
	trackAuth(filesErr)
	trackAuth(modulesErr)
	trackAuth(assignmentsErr)
	trackAuth(pagesErr)
	trackAuth(discussionsErr)
	trackAuth(announcementsErr)
	trackAuth(quizzesErr)
	if authFailures > 0 {
		if verifyErr := client.verifyToken(); errors.Is(verifyErr, ErrCanvasAuth) {
			return ErrCanvasAuth
		}
	}

	items := []CanvasItem{}
	position := 0
	folderNodes := map[int64]string{}
	rootFolders := map[int64]bool{}
	folderNames := map[int64]string{}
	var folders []rawCanvasFolder
	for _, raw := range foldersData {
		var folder rawCanvasFolder
		if json.Unmarshal(raw, &folder) == nil && folder.ID != 0 {
			folders = append(folders, folder)
			folderNames[folder.ID] = folder.Name
			if folder.ParentFolderID == nil {
				rootFolders[folder.ID] = true
			}
		}
	}
	for _, folder := range folders {
		if folder.ParentFolderID == nil {
			folderNodes[folder.ID] = ""
			continue
		}
		parent := ""
		if value, ok := folderNodes[*folder.ParentFolderID]; ok {
			parent = value
		} else {
			parent = canvasSourceID(courseID, "folder", *folder.ParentFolderID)
		}
		id := canvasSourceID(courseID, "folder", folder.ID)
		folderNodes[folder.ID] = id
		parentPtr := stringPointer(parent)
		items = append(items, CanvasItem{
			ID: id, ParentID: parentPtr, CourseID: courseID, Name: folder.Name, Kind: "folder",
			Position: position, Data: map[string]any{"fullName": folder.FullName},
		})
		position++
	}
	for _, raw := range filesData {
		var file rawCanvasFile
		if json.Unmarshal(raw, &file) != nil || file.ID == 0 {
			continue
		}
		name := strings.TrimSpace(file.DisplayName)
		if name == "" {
			name = file.Filename
		}
		parent := folderNodes[file.FolderID]
		folderPath := folderNames[file.FolderID]
		if file.FolderID == 0 || rootFolders[file.FolderID] {
			parent = ""
			folderPath = ""
		}
		items = append(items, CanvasItem{
			ID: canvasSourceID(courseID, "file", file.ID), ParentID: stringPointer(parent),
			CourseID: courseID, Name: name, Kind: "file",
			SourceID: stringPointer(strconv.FormatInt(file.ID, 10)),
			Position: position,
			Data: map[string]any{
				"url":         absoluteCanvasURL(file.URL),
				"size":        file.Size,
				"contentType": file.ContentType,
				"folderPath":  folderPath,
				"updatedAt":   file.UpdatedAt,
				"filename":    file.Filename,
			},
		})
		position++
	}
	for _, raw := range modulesData {
		var module rawCanvasModule
		if json.Unmarshal(raw, &module) != nil || module.ID == 0 {
			continue
		}
		moduleID := canvasSourceID(courseID, "module", module.ID)
		items = append(items, CanvasItem{
			ID: moduleID, ParentID: nil, CourseID: courseID, Name: module.Name, Kind: "module",
			Position: position, Data: map[string]any{"position": module.Position},
		})
		position++
		for _, moduleItem := range module.Items {
			kind := moduleItemKind(moduleItem.Type)
			if kind == "" {
				continue
			}
			targetType := strings.ToLower(moduleItem.Type)
			sourceID := moduleItem.PageURL
			if sourceID == "" {
				sourceID = strconv.FormatInt(toInt64(moduleItem.ContentID), 10)
			}
			if targetType == "externalurl" || targetType == "externaltool" {
				sourceID = moduleItem.ExternalURL
			}
			itemID := fmt.Sprintf("%s:item:%d", moduleID, moduleItem.ID)
			data := map[string]any{
				"moduleItem":  true,
				"targetType":  targetType,
				"htmlUrl":     absoluteCanvasURL(moduleItem.HTMLURL),
				"externalUrl": moduleItem.ExternalURL,
			}
			if value := toInt64(moduleItem.ContentID); value != 0 {
				data["contentId"] = value
				if kind == "file" {
					data["fileId"] = value
				}
			}
			if moduleItem.PageURL != "" {
				data["pageUrl"] = moduleItem.PageURL
			}
			// 模块项的 url 是 API 端点（如 .../quizzes/80187），补一份浏览器可打开的地址。
			if moduleItem.URL != "" {
				data["apiUrl"] = moduleItem.URL
			}
			if htmlUrl, _ := data["htmlUrl"].(string); htmlUrl == "" && moduleItem.URL != "" {
				data["htmlUrl"] = moduleItem.URL
			}
			items = append(items, CanvasItem{
				ID: itemID, ParentID: stringPointer(moduleID), CourseID: courseID,
				Name: moduleItem.Title, Kind: kind, SourceID: stringPointer(sourceID),
				Position: position, Data: data,
			})
			position++
		}
	}
	for _, raw := range assignmentsData {
		var assignment rawCanvasAssignment
		if json.Unmarshal(raw, &assignment) != nil || assignment.ID == 0 {
			continue
		}
		// Canvas 的测验在作业接口里也会出现（submission_types 含 online_quiz），
		// 若照收会与 /quizzes 列表重复。测验只在 quiz 里显示，这里跳过这类作业。
		if isQuizAssignment(assignment.SubmissionTypes) {
			continue
		}
		submissionState := "unsubmitted"
		var submittedAt, score any
		if assignment.Submission != nil {
			submissionState = assignment.Submission.WorkflowState
			if assignment.Submission.SubmittedAt != nil {
				submittedAt = *assignment.Submission.SubmittedAt
			}
			if assignment.Submission.Score != nil {
				score = *assignment.Submission.Score
			}
		}
		data := map[string]any{
			"htmlUrl":         absoluteCanvasURL(assignment.HTMLURL),
			"description":     assignment.Description,
			"points":          assignment.PointsPossible,
			"submissionState": submissionState,
			"submittedAt":     submittedAt,
			"score":           score,
			"published":       assignment.Published,
			"submissionTypes": assignment.SubmissionTypes,
		}
		items = append(items, CanvasItem{
			ID: canvasSourceID(courseID, "assignment", assignment.ID), ParentID: nil,
			CourseID: courseID, Name: assignment.Name, Kind: "assignment",
			SourceID: stringPointer(strconv.FormatInt(assignment.ID, 10)),
			DueAt:    assignment.DueAt, Position: position, Data: data,
		})
		position++
	}
	for _, raw := range quizzesData {
		var quiz rawCanvasQuiz
		if json.Unmarshal(raw, &quiz) != nil || quiz.ID == 0 {
			continue
		}
		items = append(items, CanvasItem{
			ID: canvasSourceID(courseID, "quiz", quiz.ID), ParentID: nil, CourseID: courseID,
			Name: quiz.Title, Kind: "quiz", SourceID: stringPointer(strconv.FormatInt(quiz.ID, 10)),
			DueAt: quiz.DueAt, Position: position,
			Data: map[string]any{
				"htmlUrl":       absoluteCanvasURL(quiz.HTMLURL),
				"description":   quiz.Description,
				"points":        quiz.PointsPossible,
				"quizType":      quiz.QuizType,
				"questionCount": quiz.QuestionCount,
				"published":     quiz.Published,
			},
		})
		position++
	}
	for _, raw := range pagesData {
		var page rawCanvasPage
		if json.Unmarshal(raw, &page) != nil || page.URL == "" {
			continue
		}
		items = append(items, CanvasItem{
			ID: canvasSourceID(courseID, "page", page.URL), ParentID: nil, CourseID: courseID,
			Name: page.Title, Kind: "page", SourceID: stringPointer(page.URL),
			Position: position,
			Data: map[string]any{
				"url":       page.URL,
				"updatedAt": page.UpdatedAt,
			},
		})
		position++
	}
	seenDiscussion := map[int64]bool{}
	for _, raw := range discussionsData {
		var topic rawCanvasDiscussion
		if json.Unmarshal(raw, &topic) != nil || topic.ID == 0 {
			continue
		}
		seenDiscussion[topic.ID] = true
		items = append(items, CanvasItem{
			ID: canvasSourceID(courseID, "discussion", topic.ID), ParentID: nil, CourseID: courseID,
			Name: topic.Title, Kind: "discussion", SourceID: stringPointer(strconv.FormatInt(topic.ID, 10)),
			Position: position,
			Data: map[string]any{
				"htmlUrl":        absoluteCanvasURL(topic.HTMLURL),
				"isAnnouncement": false,
				"postedAt":       topic.PostedAt,
			},
		})
		position++
	}
	for _, raw := range announcementsData {
		var topic rawCanvasDiscussion
		if json.Unmarshal(raw, &topic) != nil || topic.ID == 0 || seenDiscussion[topic.ID] {
			continue
		}
		seenDiscussion[topic.ID] = true
		items = append(items, CanvasItem{
			ID: canvasSourceID(courseID, "discussion", topic.ID), ParentID: nil, CourseID: courseID,
			Name: topic.Title, Kind: "discussion", SourceID: stringPointer(strconv.FormatInt(topic.ID, 10)),
			Position: position,
			Data: map[string]any{
				"htmlUrl":        absoluteCanvasURL(topic.HTMLURL),
				"isAnnouncement": true,
				"postedAt":       topic.PostedAt,
			},
		})
		position++
	}

	// 同一文件可能同时出现在 files 列表和模块条目里。这里只合并，不删除：
	// 模块是独立视图（模块页签按模块分组），删掉模块条目会让「课件」「习题课」
	// 这类只有模块、没有独立文件夹的模块变成空目录；文件页签由前端自己去重。
	// 模块条目本身不带下载地址，把 files 列表里的 url/size/contentType 补进来，
	// 否则每次预览都要再查一次文件详情。
	{
		fileData := map[string]CanvasItem{}
		for _, item := range items {
			if item.Kind == "file" && item.SourceID != nil && strings.Contains(item.ID, ":file:") {
				fileData[*item.SourceID] = item
			}
		}
		mergeInto := func(dst CanvasItem, src CanvasItem) CanvasItem {
			merged := map[string]any{}
			for key, value := range dst.Data {
				merged[key] = value
			}
			for _, key := range []string{"url", "size", "contentType", "filename", "folderPath", "updatedAt"} {
				if existing, ok := merged[key]; ok && existing != nil && existing != "" && existing != float64(0) {
					continue
				}
				if value, ok := src.Data[key]; ok && value != nil && value != "" {
					merged[key] = value
				}
			}
			dst.Data = merged
			return dst
		}
		for index, item := range items {
			if item.Kind != "file" || item.SourceID == nil {
				continue
			}
			if strings.Contains(item.ID, ":file:") {
				continue
			}
			if source, ok := fileData[*item.SourceID]; ok {
				items[index] = mergeInto(item, source)
			}
		}
	}

	syncedAt := Now()
	err = Tx(ctx, c.db, func(tx *sql.Tx) error {
		if _, err := tx.Exec(`DELETE FROM canvas_sources WHERE course_id = ?`, courseID); err != nil {
			return err
		}
		statement, err := tx.Prepare(`INSERT INTO canvas_sources
			(id, course_id, parent_id, name, kind, source_id, due_at, position, data)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`)
		if err != nil {
			return err
		}
		defer statement.Close()
		for _, item := range items {
			data, _ := json.Marshal(item.Data)
			if _, err := statement.Exec(item.ID, item.CourseID, nullableTextPtr(item.ParentID), item.Name,
				item.Kind, nullableTextPtr(item.SourceID), nullableTextPtr(item.DueAt), item.Position, string(data)); err != nil {
				return err
			}
		}
		_, err = tx.Exec(`UPDATE canvas_courses SET synced_at = ?, error = NULL WHERE id = ?`, syncedAt, courseID)
		return err
	})
	if err != nil {
		return err
	}
	if c.emit != nil {
		c.emit("canvas.course.synced", map[string]any{"courseId": courseID, "name": courseName, "syncedAt": syncedAt})
	}
	return nil
}

func nullableTextPtr(value *string) any {
	if value == nil || strings.TrimSpace(*value) == "" {
		return nil
	}
	return strings.TrimSpace(*value)
}

func folderPathOf(item CanvasItem) string {
	value, _ := item.Data["folderPath"].(string)
	return value
}

func stringPointer(value string) *string {
	if value == "" {
		return nil
	}
	return &value
}

func isQuizAssignment(types []string) bool {
	for _, value := range types {
		if strings.EqualFold(strings.TrimSpace(value), "online_quiz") {
			return true
		}
	}
	return false
}

func moduleItemKind(value string) string {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "file":
		return "file"
	case "assignment":
		return "assignment"
	case "quiz":
		return "quiz"
	case "page":
		return "page"
	case "discussion":
		return "discussion"
	case "externalurl", "externaltool":
		return "link"
	default:
		return ""
	}
}

func absoluteCanvasURL(value string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return ""
	}
	if strings.HasPrefix(value, "http://") || strings.HasPrefix(value, "https://") {
		return value
	}
	return canvasOrigin() + value
}

func (c *Canvas) State() (CanvasState, error) {
	state := CanvasState{Connected: c.Connected(), Token: c.loadToken() != "", Courses: []CanvasCourse{}, Items: []CanvasItem{}}
	rows, err := c.db.Query(`SELECT id, name, term, code, synced_at, error, archived FROM canvas_courses
		ORDER BY term DESC, name`)
	if err != nil {
		return CanvasState{}, err
	}
	for rows.Next() {
		var course CanvasCourse
		var syncedAt, courseError sql.NullString
		var archived int
		if err := rows.Scan(&course.ID, &course.Name, &course.Term, &course.Code, &syncedAt, &courseError, &archived); err != nil {
			_ = rows.Close()
			return CanvasState{}, err
		}
		course.Archived = archived == 1
		if syncedAt.Valid {
			value := syncedAt.String
			course.SyncedAt = &value
			if state.SyncedAt == nil || value > *state.SyncedAt {
				state.SyncedAt = &value
			}
		}
		if courseError.Valid {
			value := courseError.String
			course.Error = &value
		}
		state.Courses = append(state.Courses, course)
	}
	_ = rows.Close()
	itemRows, err := c.db.Query(`SELECT id, parent_id, course_id, name, kind, source_id, due_at, position, data
		FROM canvas_sources ORDER BY course_id, position, name`)
	if err != nil {
		return CanvasState{}, err
	}
	defer itemRows.Close()
	for itemRows.Next() {
		var item CanvasItem
		var parentID, sourceID, dueAt sql.NullString
		var data string
		if err := itemRows.Scan(&item.ID, &parentID, &item.CourseID, &item.Name, &item.Kind, &sourceID, &dueAt, &item.Position, &data); err != nil {
			return CanvasState{}, err
		}
		if parentID.Valid {
			value := parentID.String
			item.ParentID = &value
		}
		if sourceID.Valid {
			value := sourceID.String
			item.SourceID = &value
		}
		if dueAt.Valid {
			value := dueAt.String
			item.DueAt = &value
		}
		_ = json.Unmarshal([]byte(data), &item.Data)
		state.Items = append(state.Items, item)
	}
	return state, nil
}

func (c *Canvas) emitState() {
	if c.emit == nil {
		return
	}
	if state, err := c.State(); err == nil {
		c.emit("canvas.state", state)
	}
}

func (c *Canvas) findSource(id string) (CanvasItem, error) {
	var item CanvasItem
	var parentID, sourceID, dueAt sql.NullString
	var data string
	err := c.db.QueryRow(`SELECT id, parent_id, course_id, name, kind, source_id, due_at, position, data
		FROM canvas_sources WHERE id = ?`, id).
		Scan(&item.ID, &parentID, &item.CourseID, &item.Name, &item.Kind, &sourceID, &dueAt, &item.Position, &data)
	if errors.Is(err, sql.ErrNoRows) {
		return CanvasItem{}, errors.New("资料不存在，请先同步课程")
	}
	if err != nil {
		return CanvasItem{}, err
	}
	if parentID.Valid {
		value := parentID.String
		item.ParentID = &value
	}
	if sourceID.Valid {
		value := sourceID.String
		item.SourceID = &value
	}
	if dueAt.Valid {
		value := dueAt.String
		item.DueAt = &value
	}
	_ = json.Unmarshal([]byte(data), &item.Data)
	return item, nil
}

func (c *Canvas) findSourceBySourceID(courseID int64, kind, sourceID string) (CanvasItem, bool) {
	var item CanvasItem
	var parentID, source, dueAt sql.NullString
	var data string
	err := c.db.QueryRow(`SELECT id, parent_id, course_id, name, kind, source_id, due_at, position, data
		FROM canvas_sources WHERE course_id = ? AND kind = ? AND source_id = ? LIMIT 1`,
		courseID, kind, sourceID).
		Scan(&item.ID, &parentID, &item.CourseID, &item.Name, &item.Kind, &source, &dueAt, &item.Position, &data)
	if err != nil {
		return CanvasItem{}, false
	}
	if parentID.Valid {
		value := parentID.String
		item.ParentID = &value
	}
	if source.Valid {
		value := source.String
		item.SourceID = &value
	}
	if dueAt.Valid {
		value := dueAt.String
		item.DueAt = &value
	}
	_ = json.Unmarshal([]byte(data), &item.Data)
	return item, true
}

func (c *Canvas) cachePath(courseID, fileID int64, name string) string {
	dir := filepath.Join(c.paths.CanvasDir, strconv.FormatInt(courseID, 10))
	_ = os.MkdirAll(dir, 0o755)
	safe := sanitizeFilename(name, strconv.FormatInt(fileID, 10))
	return filepath.Join(dir, fmt.Sprintf("%d-%s", fileID, safe))
}

func (c *Canvas) sourceLock(id string) *sync.Mutex {
	value, _ := c.download.LoadOrStore(id, &sync.Mutex{})
	return value.(*sync.Mutex)
}

func (c *Canvas) DownloadSource(ctx context.Context, id string) (string, error) {
	item, err := c.findSource(id)
	if err != nil {
		return "", err
	}
	return c.downloadItem(ctx, item)
}

func (c *Canvas) downloadItem(ctx context.Context, item CanvasItem) (string, error) {
	if item.Kind != "file" {
		return "", errors.New("该资料不是文件")
	}
	sourceID := ""
	if item.SourceID != nil {
		sourceID = *item.SourceID
	}
	fileID, _ := strconv.ParseInt(sourceID, 10, 64)
	if fileID == 0 {
		return "", errors.New("文件 ID 无效")
	}
	lock := c.sourceLock(item.ID)
	lock.Lock()
	defer lock.Unlock()
	name := item.Name
	if value, ok := item.Data["filename"].(string); ok && strings.TrimSpace(value) != "" {
		name = value
	}
	target := c.cachePath(item.CourseID, fileID, name)
	if info, err := os.Stat(target); err == nil && info.Size() > 0 {
		if validCacheFile(target, name) {
			return target, nil
		}
		// 以前会把 Canvas 登录页 HTML 当成 PDF 落盘，坏缓存直接清掉重下。
		_ = os.Remove(target)
	}
	// 批量导出一份课件可能持续很久，中途 Canvas 会话过期时静默重建一次 SSO 并重试当前文件，
	// 否则旧会话一直留在缓存里，后续每个文件都会直接报“登录已失效”。
	for attempt := 0; attempt < 2; attempt++ {
		pathValue, err := c.downloadItemOnce(ctx, item, target, name)
		if err == nil {
			return pathValue, nil
		}
		authExpired := errors.Is(err, ErrCanvasAuth) || errors.Is(err, errCanvasBadContent)
		if attempt > 0 || !authExpired || c.campus == nil || !c.campus.Connected() {
			return "", err
		}
		c.clearCampusClient()
		slog.Info("canvas download session expired, renewing sso", "file", name)
		if _, clientErr := c.client(); clientErr != nil {
			return "", ErrCanvasAuth
		}
	}
	return "", ErrCanvasAuth
}

func (c *Canvas) downloadItemOnce(ctx context.Context, item CanvasItem, target, name string) (string, error) {
	rawURL, _ := item.Data["url"].(string)
	if rawURL == "" {
		file, err := c.fetchFile(ctx, item.CourseID, itemFileID(item))
		if err != nil {
			return "", err
		}
		rawURL = absoluteCanvasURL(file.URL)
	}
	if rawURL == "" {
		return "", errors.New("该文件没有下载地址")
	}
	canvasClient, err := c.client()
	if err != nil {
		return "", err
	}
	client := &http.Client{Timeout: 5 * time.Minute, Jar: canvasClient.jar(), CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return "", err
	}
	if strings.HasPrefix(rawURL, canvasOrigin()) {
		canvasClient.applyAuth(request)
		canvasXHRHeaders(request)
	} else {
		request.Header.Set("User-Agent", "SJTU-Desktop/0.1")
	}
	response, err := client.Do(request)
	if err != nil {
		return "", fmt.Errorf("下载失败：%w", err)
	}
	var body io.ReadCloser
	var expected int64
	contentType := ""
	if response.StatusCode >= 300 && response.StatusCode < 400 {
		location := response.Header.Get("Location")
		_ = response.Body.Close()
		if location == "" {
			return "", errors.New("Canvas 没有返回下载地址")
		}
		resolved, _ := request.URL.Parse(location)
		if resolved != nil && isCanvasLoginURL(resolved) {
			c.invalidateCanvasClient(canvasClient)
			return "", ErrCanvasAuth
		}
		plain := &http.Client{Timeout: 5 * time.Minute}
		second, err := plain.Get(location)
		if err != nil {
			return "", fmt.Errorf("下载失败：%w", err)
		}
		if second.StatusCode != http.StatusOK {
			_ = second.Body.Close()
			return "", fmt.Errorf("下载失败：HTTP %d", second.StatusCode)
		}
		body = second.Body
		expected = second.ContentLength
		contentType = second.Header.Get("Content-Type")
	} else if response.StatusCode == http.StatusOK {
		body = response.Body
		expected = response.ContentLength
		contentType = response.Header.Get("Content-Type")
	} else {
		_ = response.Body.Close()
		if response.StatusCode == http.StatusUnauthorized {
			c.invalidateCanvasClient(canvasClient)
			return "", ErrCanvasAuth
		}
		return "", fmt.Errorf("下载失败：HTTP %d", response.StatusCode)
	}
	defer body.Close()
	temp, err := os.CreateTemp(filepath.Dir(target), ".canvas-*.tmp")
	if err != nil {
		return "", err
	}
	tempName := temp.Name()
	defer os.Remove(tempName)
	written, err := io.Copy(temp, io.LimitReader(body, 1<<30))
	if err != nil {
		_ = temp.Close()
		return "", err
	}
	if err := temp.Close(); err != nil {
		return "", err
	}
	// 上游有时只给前一段就断流，read 仍正常返回 EOF；若期望长度已知但偏短，
	// 视为下载不完整，不要落盘成缓存，否则会缓存一个打不开的半截文件。
	if expected > 0 && written != expected {
		return "", fmt.Errorf("下载不完整（%d/%d 字节），请重试", written, expected)
	}
	if err := verifyDownloadedFile(tempName, name, contentType); err != nil {
		if errors.Is(err, errCanvasBadContent) {
			c.invalidateCanvasClient(canvasClient)
		}
		return "", err
	}
	if err := os.Rename(tempName, target); err != nil {
		return "", err
	}
	_, _ = c.db.Exec(`INSERT INTO canvas_cache (source_id, path, size, cached_at) VALUES (?, ?, ?, ?)
		ON CONFLICT(source_id) DO UPDATE SET path = excluded.path, size = excluded.size, cached_at = excluded.cached_at`,
		item.ID, target, written, Now())
	return target, nil
}

// isCanvasLoginURL 判断下载重定向是否落到了登录页——Canvas 会话失效时
// 下载接口会 302 到 /login，登录页本身是 200 的 HTML，不拦住就会当成文件缓存。
func isCanvasLoginURL(target *url.URL) bool {
	if target == nil {
		return false
	}
	pathValue := strings.ToLower(strings.TrimSuffix(target.Path, "/"))
	return pathValue == "/login" || pathValue == "/login/openid_connect" ||
		strings.HasPrefix(pathValue, "/login/") || strings.Contains(pathValue, "/saml") ||
		strings.Contains(pathValue, "jaccount")
}

func verifyDownloadedFile(filePath, name, contentType string) error {
	head := make([]byte, 512)
	file, err := os.Open(filePath)
	if err != nil {
		return err
	}
	n, _ := file.Read(head)
	_ = file.Close()
	head = head[:n]
	lowerType := strings.ToLower(strings.TrimSpace(contentType))
	if strings.HasPrefix(lowerType, "text/html") || strings.HasPrefix(strings.TrimSpace(strings.ToLower(string(head))), "<!doctype html") ||
		strings.HasPrefix(strings.TrimSpace(strings.ToLower(string(head))), "<html") {
		return errCanvasBadContent
	}
	ext := strings.TrimPrefix(strings.ToLower(filepath.Ext(name)), ".")
	want := binaryExtensions[ext]
	if want == "application/pdf" && !bytes.HasPrefix(head, []byte("%PDF-")) {
		return errors.New("下载到的内容不是有效的 PDF，请稍后重试")
	}
	if strings.HasPrefix(want, "application/vnd.openxmlformats-officedocument") || want == "application/zip" {
		if !bytes.HasPrefix(head, []byte("PK")) {
			return errors.New("下载到的文件已损坏，请稍后重试")
		}
	}
	if want == "image/jpeg" && !bytes.HasPrefix(head, []byte{0xFF, 0xD8}) {
		return errors.New("下载到的图片已损坏，请稍后重试")
	}
	if want == "image/png" && !bytes.HasPrefix(head, []byte{0x89, 'P', 'N', 'G'}) {
		return errors.New("下载到的图片已损坏，请稍后重试")
	}
	return nil
}

func validCacheFile(filePath, name string) bool {
	ext := strings.TrimPrefix(strings.ToLower(filepath.Ext(name)), ".")
	head := make([]byte, 16)
	file, err := os.Open(filePath)
	if err != nil {
		return false
	}
	n, _ := file.Read(head)
	_ = file.Close()
	head = head[:n]
	if ext == "pdf" {
		return bytes.HasPrefix(head, []byte("%PDF-"))
	}
	if ext == "docx" || ext == "xlsx" || ext == "pptx" || ext == "zip" {
		return bytes.HasPrefix(head, []byte("PK"))
	}
	if ext == "jpg" || ext == "jpeg" {
		return bytes.HasPrefix(head, []byte{0xFF, 0xD8})
	}
	if ext == "png" {
		return bytes.HasPrefix(head, []byte{0x89, 'P', 'N', 'G'})
	}
	return true
}

type rawCanvasFileDetail struct {
	URL         string `json:"url"`
	DisplayName string `json:"display_name"`
	Filename    string `json:"filename"`
	ContentType string `json:"content_type"`
	Size        int64  `json:"size"`
}

func (c *Canvas) fetchFile(ctx context.Context, courseID, fileID int64) (rawCanvasFileDetail, error) {
	client, err := c.client()
	if err != nil {
		return rawCanvasFileDetail{}, err
	}
	var file rawCanvasFileDetail
	err = client.getOne(fmt.Sprintf("/courses/%d/files/%d", courseID, fileID), nil, &file)
	return file, err
}

func (c *Canvas) ReadSource(ctx context.Context, id string) (DocumentContent, error) {
	item, err := c.findSource(id)
	if err != nil {
		return DocumentContent{}, err
	}
	if item.Data != nil {
		if moduleItem, _ := item.Data["moduleItem"].(bool); moduleItem {
			return c.readModuleItem(ctx, item)
		}
	}
	switch item.Kind {
	case "file":
		return c.readFile(ctx, item)
	case "assignment":
		return c.readAssignment(ctx, item)
	case "quiz":
		return c.readQuiz(ctx, item)
	case "page":
		return c.readPage(ctx, item)
	case "discussion":
		return c.readDiscussion(ctx, item)
	case "link":
		urlValue, _ := item.Data["externalUrl"].(string)
		return DocumentContent{
			Title: item.Name, Format: "link", Text: urlValue, ReadOnly: true,
			Size: 0, Message: "外部链接",
		}, nil
	default:
		return DocumentContent{}, errors.New("请选择文件、作业或页面")
	}
}

func (c *Canvas) readModuleItem(ctx context.Context, item CanvasItem) (DocumentContent, error) {
	targetType, _ := item.Data["targetType"].(string)
	switch targetType {
	case "file":
		fileID := toInt64(item.Data["contentId"])
		if fileID == 0 {
			fileID = toInt64(item.Data["fileId"])
		}
		if fileID != 0 {
			if target, ok := c.findSourceBySourceID(item.CourseID, "file", strconv.FormatInt(fileID, 10)); ok {
				return c.readFile(ctx, target)
			}
		}
		file, err := c.fetchFile(ctx, item.CourseID, fileID)
		if err != nil {
			return DocumentContent{}, err
		}
		return c.readFileData(ctx, item.CourseID, fileID, firstNonEmpty(file.DisplayName, item.Name), file.URL, file.ContentType, file.Size)
	case "assignment":
		contentID := toInt64(item.Data["contentId"])
		if contentID != 0 {
			if target, ok := c.findSourceBySourceID(item.CourseID, "assignment", strconv.FormatInt(contentID, 10)); ok {
				return c.readAssignment(ctx, target)
			}
		}
		return DocumentContent{}, errors.New("模块引用的作业尚未同步，请先同步课程")
	case "quiz":
		contentID := toInt64(item.Data["contentId"])
		if contentID != 0 {
			if target, ok := c.findSourceBySourceID(item.CourseID, "quiz", strconv.FormatInt(contentID, 10)); ok {
				return c.readQuiz(ctx, target)
			}
			return c.readQuizID(ctx, item.CourseID, contentID, item.Name)
		}
		return DocumentContent{}, errors.New("模块引用的测验缺少 ID")
	case "page":
		pageURL, _ := item.Data["pageUrl"].(string)
		if pageURL == "" {
			pageURL = *item.SourceID
		}
		if target, ok := c.findSourceBySourceID(item.CourseID, "page", pageURL); ok {
			return c.readPage(ctx, target)
		}
		return c.readPageURL(ctx, item.CourseID, pageURL, item.Name)
	case "discussion":
		contentID := toInt64(item.Data["contentId"])
		if contentID != 0 {
			if target, ok := c.findSourceBySourceID(item.CourseID, "discussion", strconv.FormatInt(contentID, 10)); ok {
				return c.readDiscussion(ctx, target)
			}
		}
		return c.readDiscussionID(ctx, item.CourseID, contentID, item.Name)
	case "externalurl", "externaltool":
		urlValue, _ := item.Data["externalUrl"].(string)
		return DocumentContent{Title: item.Name, Format: "link", Text: urlValue, ReadOnly: true, Message: "外部链接"}, nil
	default:
		return DocumentContent{}, errors.New("暂不支持该模块项")
	}
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	return ""
}

func (c *Canvas) readFile(ctx context.Context, item CanvasItem) (DocumentContent, error) {
	name, _ := item.Data["filename"].(string)
	if name == "" {
		name = item.Name
	}
	contentType, _ := item.Data["contentType"].(string)
	size := int64(0)
	if value, ok := item.Data["size"].(float64); ok {
		size = int64(value)
	}
	return c.previewFile(ctx, item, name, contentType, size)
}

func (c *Canvas) readFileData(ctx context.Context, courseID, fileID int64, name, rawURL, contentType string, size int64) (DocumentContent, error) {
	item := CanvasItem{
		ID: canvasSourceID(courseID, "file", fileID), CourseID: courseID, Name: name, Kind: "file",
		SourceID: stringPointer(strconv.FormatInt(fileID, 10)),
		Data:     map[string]any{"url": absoluteCanvasURL(rawURL), "contentType": contentType, "size": size, "filename": name},
	}
	return c.previewFile(ctx, item, name, contentType, size)
}

func proxyPreviewFormat(format string) bool {
	switch format {
	case "pdf", "docx", "xlsx", "pptx", "doc", "ppt", "image", "video", "audio":
		return true
	default:
		return false
	}
}

func (c *Canvas) previewFile(ctx context.Context, item CanvasItem, name, contentType string, size int64) (DocumentContent, error) {
	if decoded, err := url.PathUnescape(name); err == nil && strings.TrimSpace(decoded) != "" {
		name = decoded
	}
	ext := strings.TrimPrefix(strings.ToLower(filepath.Ext(name)), ".")
	format := formatOf(name, ext, false)
	if known, ok := binaryExtensions[ext]; ok && proxyPreviewFormat(format) {
		// 先看本地缓存：Canvas 的下载接口是 302 跳到对象存储，PDF 阅读器会发多次
		// Range 请求，每走一次代理都要重新申请一次下载地址。
		// 已缓存则直接用本地文件；未缓存则整份下载一次落盘后再本地预览。
		cachePath := c.cachePath(item.CourseID, itemFileID(item), name)
		if info, statErr := os.Stat(cachePath); statErr == nil && info.Size() > 0 {
			if validCacheFile(cachePath, name) {
				return c.documentFromFile(cachePath, name, contentType, size, item.CourseID, itemFileID(item))
			}
			_ = os.Remove(cachePath)
		}
		if target, err := c.downloadItem(ctx, item); err == nil && target != "" {
			return c.documentFromFile(target, name, contentType, size, item.CourseID, itemFileID(item))
		} else if errors.Is(err, ErrCanvasAuth) || errors.Is(err, errCanvasBadContent) {
			return DocumentContent{}, err
		}
		// 下载失败时退回流式代理，至少能让小文件或已软链的资源显示出来。
		rawURL, _ := item.Data["url"].(string)
		if rawURL == "" {
			file, err := c.fetchFile(ctx, item.CourseID, itemFileID(item))
			if err != nil {
				return DocumentContent{}, err
			}
			rawURL = absoluteCanvasURL(file.URL)
			if contentType == "" {
				contentType = file.ContentType
			}
		}
		if rawURL == "" {
			return DocumentContent{}, errors.New("该文件没有预览地址")
		}
		headers := http.Header{}
		if strings.HasPrefix(rawURL, canvasOrigin()) {
			proxyClient, clientErr := c.client()
			if clientErr != nil {
				return DocumentContent{}, clientErr
			}
			headers = proxyClient.authProxyHeaders(rawURL)
		}
		resourceURL := c.media.AddProxy(rawURL, headers, &http.Client{Timeout: 0},
			name, firstNonEmpty(contentType, known), time.Hour)
		return DocumentContent{
			Title: name, Size: size, Format: format, ResourceURL: resourceURL,
			ReadOnly: true, ModifiedAt: Now(),
		}, nil
	}
	target, err := c.downloadItem(ctx, item)
	if err != nil {
		return DocumentContent{}, err
	}
	return c.documentFromFile(target, name, contentType, size, item.CourseID, itemFileID(item))
}

func itemFileID(item CanvasItem) int64 {
	sourceID := ""
	if item.SourceID != nil {
		sourceID = *item.SourceID
	}
	fileID, _ := strconv.ParseInt(sourceID, 10, 64)
	return fileID
}

func (c *Canvas) documentFromFile(pathValue, name, contentType string, size int64, courseID, fileID int64) (DocumentContent, error) {
	return documentFromLocalFile(c.media, pathValue, name, contentType, size)
}

func documentFromLocalFile(media *MediaServer, pathValue, name, contentType string, size int64) (DocumentContent, error) {
	ext := strings.TrimPrefix(strings.ToLower(filepath.Ext(name)), ".")
	content := DocumentContent{
		Path: pathValue, Title: name, Size: size, ReadOnly: true,
		ModifiedAt: Now(),
	}
	if contentType == "" {
		contentType = mimeForFile(pathValue)
	}
	if known, ok := binaryExtensions[ext]; ok {
		content.Format = formatOf(pathValue, ext, false)
		content.ResourceURL, _ = media.AddFile(pathValue, name, firstNonEmpty(contentType, known), time.Hour)
		return content, nil
	}
	data, err := os.ReadFile(pathValue)
	if err != nil {
		return DocumentContent{}, err
	}
	if looksBinary(data) {
		content.Format = "binary"
		content.ResourceURL, _ = media.AddFile(pathValue, name, "application/octet-stream", time.Hour)
		content.Message = "二进制文件，可用系统默认应用打开"
		return content, nil
	}
	content.Format = formatOf(pathValue, ext, true)
	if len(data) > 1<<20 {
		data = data[:1<<20]
		content.Message = "文件大于 1 MB，当前为只读预览"
	}
	if len(data) >= 3 && data[0] == 0xEF && data[1] == 0xBB && data[2] == 0xBF {
		data = data[3:]
	}
	content.Text = string(data)
	return content, nil
}

func (c *Canvas) readAssignment(ctx context.Context, item CanvasItem) (DocumentContent, error) {
	description, _ := item.Data["description"].(string)
	client, clientErr := c.client()
	if clientErr != nil && strings.TrimSpace(description) == "" {
		return DocumentContent{}, clientErr
	}
	if strings.TrimSpace(description) == "" && client != nil {
		var assignment rawCanvasAssignment
		sourceID := ""
		if item.SourceID != nil {
			sourceID = *item.SourceID
		}
		if err := client.getOne(fmt.Sprintf("/courses/%d/assignments/%s", item.CourseID, sourceID), nil, &assignment); err == nil {
			description = assignment.Description
		}
	}
	if client != nil {
		description = c.rewriteCanvasAssets(client, description)
	}
	return DocumentContent{
		Title: item.Name, Format: "html", Text: description, ReadOnly: true, ModifiedAt: Now(),
		Meta: map[string]any{
			"kind": "assignment", "dueAt": item.DueAt, "htmlUrl": item.Data["htmlUrl"],
			"points": item.Data["points"], "submissionState": item.Data["submissionState"],
			"score": item.Data["score"], "submittedAt": item.Data["submittedAt"],
		},
	}, nil
}

func (c *Canvas) readQuiz(ctx context.Context, item CanvasItem) (DocumentContent, error) {
	sourceID := ""
	if item.SourceID != nil {
		sourceID = *item.SourceID
	}
	quizID, _ := strconv.ParseInt(sourceID, 10, 64)
	if quizID == 0 {
		return DocumentContent{}, errors.New("测验 ID 无效")
	}
	return c.readQuizID(ctx, item.CourseID, quizID, item.Name)
}

func (c *Canvas) readQuizID(ctx context.Context, courseID, quizID int64, fallbackTitle string) (DocumentContent, error) {
	client, err := c.client()
	if err != nil {
		return DocumentContent{}, err
	}
	var quiz rawCanvasQuiz
	if err := client.getOne(fmt.Sprintf("/courses/%d/quizzes/%d", courseID, quizID), nil, &quiz); err != nil {
		return DocumentContent{}, err
	}
	// 测验的题目接口对普通账号返回 401，能读到的是成绩与提交记录。
	score := any(nil)
	attemptCount := 0
	if submission, subErr := c.fetchQuizSubmission(ctx, client, courseID, quizID); subErr == nil && submission != nil {
		if submission.KeptScore != nil {
			score = *submission.KeptScore
		} else if submission.Score != nil {
			score = *submission.Score
		}
		if submission.Attempt != nil {
			attemptCount = *submission.Attempt
		}
	}
	// Canvas 里测验说明常为空、题目又不可读，纯正文会是一片空白。
	// 这时生成一份结构化说明，至少把规则（截止、时长、次数、分数）交代清楚。
	text := strings.TrimSpace(quiz.Description)
	if text == "" {
		var lines []string
		lines = append(lines, "<p>"+htmlEscape(firstNonEmpty(quiz.Title, fallbackTitle))+"</p>")
		lines = append(lines, "<ul>")
		if quiz.DueAt != nil && strings.TrimSpace(*quiz.DueAt) != "" {
			lines = append(lines, "<li>截止时间："+htmlEscape(formatCanvasTime(*quiz.DueAt))+"</li>")
		}
		if quiz.TimeLimit != nil && *quiz.TimeLimit > 0 {
			lines = append(lines, fmt.Sprintf("<li>限时：%d 分钟</li>", *quiz.TimeLimit))
		}
		if quiz.AllowedAttempts != nil {
			if *quiz.AllowedAttempts < 0 {
				lines = append(lines, "<li>可尝试次数：不限</li>")
			} else {
				lines = append(lines, fmt.Sprintf("<li>可尝试次数：%d 次</li>", *quiz.AllowedAttempts))
			}
		}
		if quiz.QuestionCount > 0 {
			lines = append(lines, fmt.Sprintf("<li>题目数量：%d 题</li>", quiz.QuestionCount))
		}
		if quiz.PointsPossible != nil {
			lines = append(lines, fmt.Sprintf("<li>满分：%v 分</li>", *quiz.PointsPossible))
		}
		if attemptCount > 0 && score != nil {
			lines = append(lines, fmt.Sprintf("<li>我的成绩：%v / %v（已尝试 %d 次）</li>", score, pointsOf(quiz.PointsPossible), attemptCount))
		} else if attemptCount > 0 {
			lines = append(lines, fmt.Sprintf("<li>已尝试 %d 次</li>", attemptCount))
		}
		lines = append(lines, "</ul>")
		lines = append(lines, "<p>测验题目需在 Canvas 中作答，点击右上角「在 Canvas 打开」进入。</p>")
		text = strings.Join(lines, "\n")
	}
	return DocumentContent{
		Title: firstNonEmpty(quiz.Title, fallbackTitle), Format: "html", Text: text,
		ReadOnly: true, ModifiedAt: Now(),
		Meta: map[string]any{
			"kind": "quiz", "dueAt": quiz.DueAt, "lockAt": quiz.LockAt,
			"htmlUrl": absoluteCanvasURL(quiz.HTMLURL), "points": quiz.PointsPossible,
			"questionCount": quiz.QuestionCount, "quizType": quiz.QuizType,
			"timeLimit": quiz.TimeLimit, "allowedAttempts": quiz.AllowedAttempts,
			"attemptCount": attemptCount, "score": score,
		},
	}, nil
}

type rawQuizSubmission struct {
	Attempt       *int     `json:"attempt"`
	Score         *float64 `json:"score"`
	KeptScore     *float64 `json:"kept_score"`
	StartedAt     string   `json:"started_at"`
	FinishedAt    string   `json:"finished_at"`
	WorkflowState string   `json:"workflow_state"`
}

func (c *Canvas) fetchQuizSubmission(ctx context.Context, client *canvasClient, courseID, quizID int64) (*rawQuizSubmission, error) {
	var payload struct {
		QuizSubmissions []rawQuizSubmission `json:"quiz_submissions"`
	}
	if err := client.getOne(fmt.Sprintf("/courses/%d/quizzes/%d/submission", courseID, quizID), nil, &payload); err != nil {
		return nil, err
	}
	if len(payload.QuizSubmissions) == 0 {
		return nil, nil
	}
	return &payload.QuizSubmissions[0], nil
}

func pointsOf(points *float64) any {
	if points == nil {
		return ""
	}
	return *points
}

func htmlEscape(value string) string {
	replacer := strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", "\"", "&quot;", "'", "&#39;")
	return replacer.Replace(value)
}

func formatCanvasTime(value string) string {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return ""
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339} {
		if parsed, err := time.Parse(layout, trimmed); err == nil {
			return parsed.In(time.Local).Format("2006年1月2日 15:04")
		}
	}
	return trimmed
}

func (c *Canvas) readPage(ctx context.Context, item CanvasItem) (DocumentContent, error) {
	sourceID := ""
	if item.SourceID != nil {
		sourceID = *item.SourceID
	}
	return c.readPageURL(ctx, item.CourseID, sourceID, item.Name)
}

func (c *Canvas) readPageURL(ctx context.Context, courseID int64, pageURL, fallbackTitle string) (DocumentContent, error) {
	client, err := c.client()
	if err != nil {
		return DocumentContent{}, err
	}
	var page rawCanvasPage
	if err := client.getOne(fmt.Sprintf("/courses/%d/pages/%s", courseID, url.PathEscape(pageURL)), nil, &page); err != nil {
		return DocumentContent{}, err
	}
	return DocumentContent{
		Title: firstNonEmpty(page.Title, fallbackTitle), Format: "html", Text: c.rewriteCanvasAssets(client, page.Body),
		ReadOnly: true, ModifiedAt: page.UpdatedAt,
		Meta: map[string]any{"kind": "page", "url": page.URL},
	}, nil
}

func (c *Canvas) readDiscussion(ctx context.Context, item CanvasItem) (DocumentContent, error) {
	sourceID := ""
	if item.SourceID != nil {
		sourceID = *item.SourceID
	}
	isAnnouncement, _ := item.Data["isAnnouncement"].(bool)
	return c.readDiscussionContent(ctx, item.CourseID, toInt64String(sourceID), item.Name, isAnnouncement)
}

func toInt64String(value string) int64 {
	result, _ := strconv.ParseInt(value, 10, 64)
	return result
}

func (c *Canvas) readDiscussionID(ctx context.Context, courseID, topicID int64, fallbackTitle string) (DocumentContent, error) {
	return c.readDiscussionContent(ctx, courseID, topicID, fallbackTitle, false)
}

func (c *Canvas) readDiscussionContent(ctx context.Context, courseID, topicID int64, fallbackTitle string, isAnnouncement bool) (DocumentContent, error) {
	client, err := c.client()
	if err != nil {
		return DocumentContent{}, err
	}
	var topic rawCanvasDiscussion
	if err := client.getOne(fmt.Sprintf("/courses/%d/discussion_topics/%d", courseID, topicID), nil, &topic); err != nil {
		return DocumentContent{}, err
	}
	if !isAnnouncement {
		isAnnouncement = topic.IsAnnouncement
	}
	return DocumentContent{
		Title: firstNonEmpty(topic.Title, fallbackTitle), Format: "html", Text: c.rewriteCanvasAssets(client, topic.Message),
		ReadOnly: true, ModifiedAt: topic.PostedAt,
		Meta: map[string]any{"kind": "discussion", "htmlUrl": topic.HTMLURL, "isAnnouncement": isAnnouncement},
	}, nil
}

// Canvas 正文里的图片指向 oc.sjtu.edu.cn 上的鉴权端点（如 /courses/{id}/files/{id}/preview），
// WebView 直接加载会 401；这里只把 src/srcset 改写到本地媒体代理，由它带上会话 Cookie 取回。
// 正文里的普通链接（href）保持原样，交给前端按链接打开。
var canvasAssetAttrPattern = regexp.MustCompile(`(?i)\b(src|srcset)="([^"]*)"`)

func (c *Canvas) rewriteCanvasAssets(client *canvasClient, html string) string {
	if html == "" || c.media == nil {
		return html
	}
	origin := canvasOrigin()
	proxy := func(raw string) string {
		if !strings.HasPrefix(raw, origin) {
			return raw
		}
		headers := client.authProxyHeaders(raw)
		return c.media.AddProxyCached(raw, headers, &http.Client{Timeout: 0}, path.Base(raw), time.Hour)
	}
	rewrite := func(raw string) string {
		target := strings.TrimSpace(raw)
		if target == "" || strings.HasPrefix(strings.ToLower(target), "data:") {
			return raw
		}
		if strings.HasPrefix(target, "//") {
			target = "https:" + target
		} else if strings.HasPrefix(target, "/") {
			target = origin + target
		}
		return proxy(target)
	}
	return canvasAssetAttrPattern.ReplaceAllStringFunc(html, func(match string) string {
		groups := canvasAssetAttrPattern.FindStringSubmatch(match)
		if len(groups) != 3 {
			return match
		}
		name, value := groups[1], groups[2]
		if strings.EqualFold(name, "srcset") {
			candidates := strings.Split(value, ",")
			for index, candidate := range candidates {
				parts := strings.Fields(candidate)
				if len(parts) == 0 {
					continue
				}
				parts[0] = rewrite(parts[0])
				candidates[index] = strings.Join(parts, " ")
			}
			return name + `="` + strings.Join(candidates, ", ") + `"`
		}
		return name + `="` + rewrite(value) + `"`
	})
}

func (c *Canvas) ArchiveCourse(courseID int64, archived bool) (CanvasState, error) {
	if _, err := c.db.Exec(`UPDATE canvas_courses SET archived = ? WHERE id = ?`, BoolInt(archived), courseID); err != nil {
		return CanvasState{}, err
	}
	state, _ := c.State()
	c.emitState()
	return state, nil
}

func (c *Canvas) CachedFiles() ([]CachedCourseFile, error) {
	rows, err := c.db.Query(`SELECT cc.path, c.name, s.name, s.data
		FROM canvas_cache cc
		JOIN canvas_sources s ON s.id = cc.source_id
		JOIN canvas_courses c ON c.id = s.course_id
		ORDER BY cc.cached_at DESC LIMIT 200`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := []CachedCourseFile{}
	for rows.Next() {
		var pathValue, courseName, name, data string
		if err := rows.Scan(&pathValue, &courseName, &name, &data); err != nil {
			return nil, err
		}
		var payload map[string]any
		_ = json.Unmarshal([]byte(data), &payload)
		folder, _ := payload["folderPath"].(string)
		title := courseName + "/" + name
		if folder != "" {
			title = courseName + "/" + folder + "/" + name
		}
		result = append(result, CachedCourseFile{Path: pathValue, Title: title})
	}
	return result, rows.Err()
}

func (c *Canvas) ExportCourseFiles(ctx context.Context, courseIDs []int64, dir string) (map[string]any, error) {
	dir = strings.TrimSpace(dir)
	if dir == "" {
		return nil, errors.New("请选择导出目录")
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	query := `SELECT s.id, s.course_id, s.name, s.source_id, s.data, c.name, c.term
		FROM canvas_sources s JOIN canvas_courses c ON c.id = s.course_id
		WHERE s.kind = 'file'`
	args := []any{}
	if len(courseIDs) > 0 {
		placeholders := make([]string, len(courseIDs))
		for index, id := range courseIDs {
			placeholders[index] = "?"
			args = append(args, id)
		}
		query += " AND s.course_id IN (" + strings.Join(placeholders, ",") + ")"
	}
	rows, err := c.db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	type fileRow struct {
		item       CanvasItem
		courseName string
		term       string
	}
	files := []fileRow{}
	for rows.Next() {
		var item CanvasItem
		var data, courseName, term string
		var sourceID sql.NullString
		if err := rows.Scan(&item.ID, &item.CourseID, &item.Name, &sourceID, &data, &courseName, &term); err != nil {
			_ = rows.Close()
			return nil, err
		}
		if sourceID.Valid {
			value := sourceID.String
			item.SourceID = &value
		}
		_ = json.Unmarshal([]byte(data), &item.Data)
		item.Kind = "file"
		files = append(files, fileRow{item: item, courseName: courseName, term: term})
	}
	_ = rows.Close()
	// 同一文件既在 files 列表、又被模块引用，导出时只保留一条（优先带文件夹层级的），
	// 否则会重复下载并写出同名冲突的副本。
	{
		seen := map[string]int{}
		kept := files[:0]
		for _, file := range files {
			key := file.item.ID
			if file.item.SourceID != nil {
				key = fmt.Sprintf("%d:%s", file.item.CourseID, *file.item.SourceID)
			}
			if prev, ok := seen[key]; ok {
				if folderPathOf(kept[prev].item) == "" && folderPathOf(file.item) != "" {
					kept[prev] = file
				}
				continue
			}
			seen[key] = len(kept)
			kept = append(kept, file)
		}
		files = kept
	}
	exported := 0
	failed := []string{}
	for index, file := range files {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if c.emit != nil {
			c.emit("canvas.export.progress", map[string]any{
				"done": index, "total": len(files), "current": file.item.Name,
			})
		}
		localPath, err := c.downloadItem(ctx, file.item)
		if err != nil {
			if errors.Is(err, ErrCanvasAuth) || errors.Is(err, errCanvasBadContent) {
				if c.emit != nil {
					c.emit("canvas.export.progress", map[string]any{"done": index, "total": len(files), "current": ""})
				}
				return nil, ErrCanvasAuth
			}
			failed = append(failed, file.courseName+"/"+file.item.Name+"："+err.Error())
			continue
		}
		folderPath, _ := file.item.Data["folderPath"].(string)
		relative := filepath.Join(safePathSegments(file.term), safePathSegments(file.courseName), safePathSegments(folderPath), file.item.Name)
		target := filepath.Join(dir, relative)
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			failed = append(failed, file.item.Name+"："+err.Error())
			continue
		}
		if err := copyFile(localPath, target); err != nil {
			failed = append(failed, file.item.Name+"："+err.Error())
			continue
		}
		exported++
	}
	if c.emit != nil {
		c.emit("canvas.export.progress", map[string]any{"done": len(files), "total": len(files), "current": ""})
	}
	return map[string]any{"dir": dir, "exported": exported, "failed": failed}, nil
}

func safePathSegments(value string) string {
	value = strings.ReplaceAll(value, "\\", "/")
	parts := strings.Split(value, "/")
	clean := []string{}
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part == "" || part == "." || part == ".." {
			continue
		}
		clean = append(clean, sanitizeFilename(part, "item"))
	}
	return filepath.Join(clean...)
}

func copyFile(source, target string) error {
	input, err := os.Open(source)
	if err != nil {
		return err
	}
	defer input.Close()
	output, err := os.Create(target)
	if err != nil {
		return err
	}
	defer output.Close()
	_, err = io.Copy(output, input)
	return err
}

func (c *Canvas) ExportFileTo(ctx context.Context, sourceID, projectRoot string) (string, error) {
	item, err := c.findSource(sourceID)
	if err != nil {
		return "", err
	}
	localPath, err := c.downloadItem(ctx, item)
	if err != nil {
		return "", err
	}
	var courseName, term string
	_ = c.db.QueryRow(`SELECT name, term FROM canvas_courses WHERE id = ?`, item.CourseID).Scan(&courseName, &term)
	folderPath, _ := item.Data["folderPath"].(string)
	targetDir := filepath.Join(projectRoot, "Canvas", safePathSegments(courseName), safePathSegments(folderPath))
	if err := os.MkdirAll(targetDir, 0o755); err != nil {
		return "", err
	}
	target := filepath.Join(targetDir, sanitizeFilename(item.Name, "file"))
	if err := copyFile(localPath, target); err != nil {
		return "", err
	}
	return target, nil
}

func (c *Canvas) Register(router *Router) {
	router.Handle("canvas.state", func([]json.RawMessage) (any, error) {
		return c.State()
	})
	router.Handle("canvas.configure", func(args []json.RawMessage) (any, error) {
		token, err := DecodeArg[string](args, 0)
		if err != nil {
			return nil, err
		}
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		return c.Configure(ctx, token)
	})
	router.Handle("canvas.disconnect", func([]json.RawMessage) (any, error) {
		return c.Disconnect()
	})
	router.Handle("canvas.syncCourses", func([]json.RawMessage) (any, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
		defer cancel()
		return c.SyncCourses(ctx)
	})
	router.Handle("canvas.syncCourse", func(args []json.RawMessage) (any, error) {
		id, err := DecodeArg[int64](args, 0)
		if err != nil {
			return nil, err
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		defer cancel()
		return c.SyncCourse(ctx, id)
	})
	router.Handle("canvas.archiveCourse", func(args []json.RawMessage) (any, error) {
		id, err := DecodeArg[int64](args, 0)
		if err != nil {
			return nil, err
		}
		archived, err := DecodeArg[bool](args, 1)
		if err != nil {
			return nil, err
		}
		return c.ArchiveCourse(id, archived)
	})
	router.Handle("canvas.read", func(args []json.RawMessage) (any, error) {
		id, err := DecodeArg[string](args, 0)
		if err != nil {
			return nil, err
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		defer cancel()
		return c.ReadSource(ctx, id)
	})
	router.Handle("canvas.download", func(args []json.RawMessage) (any, error) {
		id, err := DecodeArg[string](args, 0)
		if err != nil {
			return nil, err
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		defer cancel()
		pathValue, err := c.DownloadSource(ctx, id)
		if err != nil {
			return nil, err
		}
		return map[string]any{"path": pathValue}, nil
	})
	router.Handle("canvas.cachedFiles", func([]json.RawMessage) (any, error) {
		return c.CachedFiles()
	})
	router.Handle("canvas.exportCourseFiles", func(args []json.RawMessage) (any, error) {
		courseIDs, err := DecodeArg[[]int64](args, 0)
		if err != nil {
			return nil, err
		}
		dir, err := DecodeArg[string](args, 1)
		if err != nil {
			return nil, err
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
		defer cancel()
		return c.ExportCourseFiles(ctx, courseIDs, dir)
	})
	router.Handle("canvas.addToProject", func(args []json.RawMessage) (any, error) {
		sourceID, err := DecodeArg[string](args, 0)
		if err != nil {
			return nil, err
		}
		dir, err := DecodeArg[string](args, 1)
		if err != nil {
			return nil, err
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		defer cancel()
		return c.ExportFileTo(ctx, sourceID, dir)
	})
}
