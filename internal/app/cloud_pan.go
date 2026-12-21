package app

// 交大云盘（pan.sjtu.edu.cn，腾讯 coFile 私有化版）。
// 鉴权链路：jAccount OAuth2 授权码 -> verify-account-login 换 user_token（30 天）
// -> space/personal 换 access_token（30 分钟）。文件下载返回的是免 cookie 的
// COS 预签名地址，可直接交给本地资源代理做流式预览。

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

var cloudPanOrigin = "https://pan.sjtu.edu.cn"

var ErrCloudPanAuth = errors.New("交大云盘会话已失效，请重新登录")

type cloudPanTeam struct {
	SpaceID string `json:"spaceId"`
	Name    string `json:"name"`
}

type cloudPanSession struct {
	UserID      int            `json:"userId"`
	UserToken   string         `json:"userToken"`
	CorpID      string         `json:"corpId"`
	LibraryID   string         `json:"libraryId"`
	SpaceID     string         `json:"spaceId"`
	DisplayName string         `json:"displayName"`
	Teams       []cloudPanTeam `json:"teams,omitempty"`
	ExpiresAt   time.Time      `json:"expiresAt"`
}

func (s cloudPanSession) valid() bool {
	return s.UserToken != "" && time.Now().Before(s.ExpiresAt)
}

// cloudPanUserExpiry trusts a positive expiresIn as-is instead of flooring
// it to an hour: claiming a longer life than the server granted only delays
// the inevitable 401. The fallback applies only when the field is absent.
func cloudPanUserExpiry(now time.Time, expiresIn int64) time.Time {
	if expiresIn <= 0 {
		return now.Add(time.Hour)
	}
	return now.Add(time.Duration(expiresIn) * time.Second)
}

// cloudPanAccessExpiry likewise trusts expiresIn, keeping a safety margin
// proportional to the granted life.
func cloudPanAccessExpiry(now time.Time, expiresIn int64) time.Time {
	if expiresIn <= 0 {
		return now.Add(25 * time.Minute)
	}
	ttl := time.Duration(expiresIn) * time.Second
	switch {
	case ttl > 90*time.Second:
		ttl -= 60 * time.Second
	case ttl > 10*time.Second:
		ttl -= 5 * time.Second
	}
	return now.Add(ttl)
}

type cloudPanAccessToken struct {
	Token     string
	SpaceID   string
	LibraryID string
	ExpiresAt time.Time
}

type CloudPanFile struct {
	Name        string `json:"name"`
	Path        string `json:"path"`
	Directory   bool   `json:"directory"`
	Size        int64  `json:"size"`
	ContentType string `json:"contentType"`
	ModifiedAt  string `json:"modifiedAt"`
	CanPreview  bool   `json:"canPreview"`
	CanDownload bool   `json:"canDownload"`
}

type CloudPanList struct {
	Path      string         `json:"path"`
	Parent    string         `json:"parent"`
	Files     []CloudPanFile `json:"files"`
	Total     int            `json:"total"`
	SpaceID   string         `json:"spaceId"`
	SpaceName string         `json:"spaceName"`
}

type CloudPanState struct {
	Connected    bool   `json:"connected"`
	Account      string `json:"account"`
	UsedBytes    int64  `json:"usedBytes"`
	TotalBytes   int64  `json:"totalBytes"`
	LastSyncedAt string `json:"lastSyncedAt"`
	Error        string `json:"error"`
}

type CloudPan struct {
	secrets *SecretStore
	campus  *CampusSession
	media   *MediaServer
	db      *sql.DB
	emit    func(string, any)

	client  *http.Client
	mu      sync.Mutex
	session cloudPanSession
	token   cloudPanAccessToken
	state   CloudPanState
	// loginMu singleflights silent re-login after a user_token 401.
	loginMu sync.Mutex

	appCtx          context.Context
	transferCtx     context.Context
	transferQueue   chan transferQueueItem
	transferMu      sync.Mutex
	transferCancels map[string]context.CancelFunc
}

func NewCloudPan(db *sql.DB, secrets *SecretStore, campus *CampusSession, media *MediaServer, emit func(string, any)) *CloudPan {
	pan := &CloudPan{
		db: db, secrets: secrets, campus: campus, media: media, emit: emit,
		client: &http.Client{Timeout: 30 * time.Second},
	}
	var stored cloudPanSession
	if ok, err := secrets.Load("cloudpan-session", &stored); err == nil && ok && stored.valid() {
		pan.session = stored
		pan.state.Connected = true
		pan.state.Account = stored.DisplayName
	}
	return pan
}

func (p *CloudPan) State() CloudPanState {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.state
}

func (p *CloudPan) setState(patch func(*CloudPanState)) {
	p.mu.Lock()
	patch(&p.state)
	state := p.state
	p.mu.Unlock()
	p.emit("cloudPan.changed", state)
}

func (p *CloudPan) deviceID() string {
	var value string
	_ = p.db.QueryRow(`SELECT value FROM meta WHERE key = 'cloudPanDevice'`).Scan(&value)
	if value != "" {
		return value
	}
	buffer := make([]byte, 16)
	if _, err := rand.Read(buffer); err != nil {
		value = fmt.Sprintf("sjtu-%d", time.Now().UnixNano())
	} else {
		value = "sjtu-" + hex.EncodeToString(buffer)
	}
	_, _ = p.db.Exec(`INSERT INTO meta (key, value) VALUES ('cloudPanDevice', ?)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value`, value)
	return value
}

// do performs a request and, on a 401, recovers once: an expired
// access_token is invalidated and re-exchanged, an expired user_token is
// silently re-logged-in through the campus jAccount session. The retry
// rewrites only the token query parameter. 403 is not retried (it can be a
// permission error) and nothing is cleared on network failures.
func (p *CloudPan) do(ctx context.Context, method, rawURL string, body string, headers map[string]string, target any) error {
	status, err := p.doOnce(ctx, p.client, method, rawURL, body, headers, target)
	if err == nil || status != http.StatusUnauthorized || !errors.Is(err, ErrCloudPanAuth) {
		return err
	}
	parsed, parseErr := url.Parse(rawURL)
	if parseErr != nil {
		return err
	}
	query := parsed.Query()
	if stale := query.Get("access_token"); stale != "" {
		fresh, refreshErr := p.refreshAccessToken(ctx, stale)
		if refreshErr != nil {
			return err
		}
		query.Set("access_token", fresh.Token)
		parsed.RawQuery = query.Encode()
		_, retryErr := p.doOnce(ctx, p.client, method, parsed.String(), body, headers, target)
		return retryErr
	}
	if stale := query.Get("user_token"); stale != "" {
		p.mu.Lock()
		current := p.session.UserToken
		p.mu.Unlock()
		// Only recover when the failed token is still the stored session;
		// a sign-out in flight must not resurrect the login.
		if current == "" || current != stale {
			return err
		}
		if reloginErr := p.reloginSilent(ctx, stale); reloginErr != nil {
			return err
		}
		p.mu.Lock()
		fresh := p.session.UserToken
		p.mu.Unlock()
		if fresh == "" || fresh == stale {
			return err
		}
		query.Set("user_token", fresh)
		parsed.RawQuery = query.Encode()
		_, retryErr := p.doOnce(ctx, p.client, method, parsed.String(), body, headers, target)
		return retryErr
	}
	return err
}

// reloginSilent re-runs the campus SSO login once per stale token;
// concurrent 401s share the result.
func (p *CloudPan) reloginSilent(ctx context.Context, staleUserToken string) error {
	if p.campus == nil || !p.campus.Connected() {
		return ErrCloudPanAuth
	}
	p.loginMu.Lock()
	defer p.loginMu.Unlock()
	p.mu.Lock()
	current := p.session
	p.mu.Unlock()
	if current.UserToken == "" {
		return ErrCloudPanAuth
	}
	if current.UserToken != staleUserToken && current.valid() {
		return nil
	}
	_, err := p.loginLocked(ctx)
	return err
}

func (p *CloudPan) doOnce(ctx context.Context, client *http.Client, method, rawURL string, body string, headers map[string]string, target any) (int, error) {
	var reader io.Reader
	if body != "" {
		reader = strings.NewReader(body)
	}
	request, err := http.NewRequestWithContext(ctx, method, rawURL, reader)
	if err != nil {
		return 0, err
	}
	request.Header.Set("User-Agent", portalUserAgent)
	request.Header.Set("Accept", "application/json, text/plain, */*")
	request.Header.Set("Origin", cloudPanOrigin)
	request.Header.Set("Referer", cloudPanOrigin+"/")
	for key, value := range headers {
		request.Header.Set(key, value)
	}
	response, err := client.Do(request)
	if err != nil {
		return 0, errors.New("无法连接交大云盘，请检查网络后重试")
	}
	defer response.Body.Close()
	data, err := io.ReadAll(io.LimitReader(response.Body, 8<<20))
	if err != nil {
		return response.StatusCode, err
	}
	if response.StatusCode == http.StatusUnauthorized || response.StatusCode == http.StatusForbidden {
		return response.StatusCode, ErrCloudPanAuth
	}
	if response.StatusCode >= 400 {
		var failure struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		}
		_ = json.Unmarshal(data, &failure)
		if failure.Message != "" {
			return response.StatusCode, fmt.Errorf("交大云盘返回 %d：%s", response.StatusCode, failure.Message)
		}
		return response.StatusCode, fmt.Errorf("交大云盘返回 HTTP %d", response.StatusCode)
	}
	if target != nil {
		if err := json.Unmarshal(data, target); err != nil {
			return response.StatusCode, fmt.Errorf("交大云盘响应格式无法识别：%w", err)
		}
	}
	return response.StatusCode, nil
}

// Login walks the jAccount SSO chain silently: the campus cookie jar already holds
// a JAAuthCookie, so the authorize endpoint redirects straight back with a code.
func (p *CloudPan) Login(ctx context.Context) (CloudPanState, error) {
	p.loginMu.Lock()
	defer p.loginMu.Unlock()
	return p.loginLocked(ctx)
}

func (p *CloudPan) loginLocked(ctx context.Context) (CloudPanState, error) {
	if !p.campus.Connected() {
		return p.State(), errors.New("请先登录教学网（交我办同一套 jAccount 账号）")
	}
	client := *p.campus.RedirectClient()
	client.Timeout = 40 * time.Second

	var orgList struct {
		OrganizationList []struct {
			Name   string `json:"name"`
			CorpID string `json:"corpId"`
		} `json:"organizationList"`
	}
	if err := p.requestWith(ctx, &client, http.MethodGet,
		cloudPanOrigin+"/user/v1/organization/login-org-list", "", nil, &orgList); err != nil {
		return p.State(), err
	}
	corpID := ""
	for _, organization := range orgList.OrganizationList {
		if strings.Contains(organization.Name, "交通") || strings.Contains(organization.Name, "交大") {
			corpID = organization.CorpID
			break
		}
	}
	if corpID == "" && len(orgList.OrganizationList) > 0 {
		corpID = orgList.OrganizationList[0].CorpID
	}
	if corpID == "" {
		return p.State(), errors.New("交大云盘没有返回可用组织")
	}

	redirect := struct {
		URL string `json:"url"`
	}{}
	if err := p.requestWith(ctx, &client, http.MethodGet,
		cloudPanOrigin+"/user/v1/sign-in/sso-login-redirect/"+url.PathEscape(corpID)+
			"?auto_redirect=false&from=web", "", nil, &redirect); err != nil {
		return p.State(), err
	}
	if redirect.URL == "" {
		return p.State(), errors.New("交大云盘没有返回单点登录地址")
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, redirect.URL, nil)
	if err != nil {
		return p.State(), err
	}
	request.Header.Set("User-Agent", portalUserAgent)
	response, err := client.Do(request)
	if err != nil {
		return p.State(), errors.New("交大云盘单点登录失败：" + err.Error())
	}
	code := ""
	if response.Request != nil && response.Request.URL != nil {
		code = response.Request.URL.Query().Get("code")
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 1<<20))
	_ = response.Body.Close()
	if code == "" {
		return p.State(), errors.New("交大云盘单点登录没有返回授权码，请重新登录教学网")
	}

	values := url.Values{}
	values.Set("device_id", p.deviceID())
	values.Set("type", "sso")
	values.Set("credential", code)
	values.Set("state", "oauth_v1_web_")
	var verified struct {
		UserID        int    `json:"userId"`
		UserToken     string `json:"userToken"`
		ExpiresIn     int64  `json:"expiresIn"`
		Organizations []struct {
			ID        int    `json:"id"`
			LibraryID string `json:"libraryId"`
			Name      string `json:"name"`
			User      struct {
				Nickname string `json:"nickname"`
			} `json:"orgUser"`
		} `json:"organizations"`
	}
	if err := p.requestWith(ctx, &client, http.MethodPost,
		cloudPanOrigin+"/user/v1/sign-in/verify-account-login/"+url.PathEscape(corpID)+"?"+values.Encode(),
		"{}", map[string]string{"Content-Type": "application/json"}, &verified); err != nil {
		return p.State(), err
	}
	if verified.UserToken == "" {
		return p.State(), ErrCloudPanAuth
	}
	session := cloudPanSession{
		UserID:    verified.UserID,
		UserToken: verified.UserToken,
		CorpID:    corpID,
		ExpiresAt: cloudPanUserExpiry(time.Now(), verified.ExpiresIn),
	}
	for _, organization := range verified.Organizations {
		if session.LibraryID == "" {
			session.LibraryID = organization.LibraryID
			session.DisplayName = firstNonEmpty(organization.User.Nickname, fmt.Sprint(verified.UserID))
		}
	}
	if session.LibraryID == "" {
		return p.State(), errors.New("交大云盘没有返回个人空间")
	}
	p.mu.Lock()
	p.session = session
	p.token = cloudPanAccessToken{}
	p.mu.Unlock()

	if err := p.refreshPersonalSpace(ctx, &client, session); err != nil {
		return p.State(), err
	}
	p.setState(func(state *CloudPanState) {
		state.Connected = true
		state.Account = session.DisplayName
		state.Error = ""
		state.LastSyncedAt = Now()
	})
	return p.State(), nil
}

func (p *CloudPan) refreshPersonalSpace(ctx context.Context, client *http.Client, session cloudPanSession) error {
	values := url.Values{}
	values.Set("user_token", session.UserToken)
	values.Set("device_id", p.deviceID())
	var personal struct {
		SpaceID   string `json:"spaceId"`
		LibraryID string `json:"libraryId"`
	}
	if err := p.requestWith(ctx, client, http.MethodPost,
		cloudPanOrigin+"/user/v1/space/1/personal?"+values.Encode(), "{}",
		map[string]string{"Content-Type": "application/json"}, &personal); err != nil {
		return err
	}
	if personal.SpaceID == "" {
		return errors.New("交大云盘没有返回个人空间标识")
	}
	session.SpaceID = personal.SpaceID
	if personal.LibraryID != "" {
		session.LibraryID = personal.LibraryID
	}
	p.mu.Lock()
	p.session = session
	p.mu.Unlock()
	if err := p.secrets.Save("cloudpan-session", session); err != nil {
		return err
	}
	var quota struct {
		Capacity string `json:"capacity"`
		Size     string `json:"size"`
	}
	_ = p.requestWith(ctx, client, http.MethodGet,
		cloudPanOrigin+"/user/v1/space/1?"+values.Encode(), "", nil, &quota)
	p.setState(func(state *CloudPanState) {
		state.UsedBytes = parseByteSize(quota.Size)
		state.TotalBytes = parseByteSize(quota.Capacity)
		state.LastSyncedAt = Now()
	})
	return nil
}

func (p *CloudPan) requestWith(ctx context.Context, client *http.Client, method, rawURL, body string, headers map[string]string, target any) error {
	// Login-flow requests use the campus cookie client directly; swapping
	// p.client would race concurrent API calls. No 401 recovery here: this
	// is the recovery path itself.
	_, err := p.doOnce(ctx, client, method, rawURL, body, headers, target)
	return err
}

// accessToken returns a valid per-space token, refreshing it when it expires.
func (p *CloudPan) accessToken(ctx context.Context, spaceID string) (cloudPanAccessToken, error) {
	p.mu.Lock()
	session := p.session
	cached := p.token
	p.mu.Unlock()
	if spaceID == "" {
		spaceID = session.SpaceID
	}
	if cached.Token != "" && cached.SpaceID == spaceID && time.Now().Before(cached.ExpiresAt) {
		return cached, nil
	}
	return p.issueAccessToken(ctx, spaceID)
}

// refreshAccessToken invalidates the stale cached token after a 401 and
// exchanges a fresh one. If another goroutine already refreshed, its token
// is reused.
func (p *CloudPan) refreshAccessToken(ctx context.Context, stale string) (cloudPanAccessToken, error) {
	p.mu.Lock()
	cached := p.token
	spaceID := cached.SpaceID
	if cached.Token == stale {
		p.token = cloudPanAccessToken{}
		cached = cloudPanAccessToken{}
	}
	p.mu.Unlock()
	if cached.Token != "" && time.Now().Before(cached.ExpiresAt) {
		return cached, nil
	}
	if spaceID == "" {
		p.mu.Lock()
		spaceID = p.session.SpaceID
		p.mu.Unlock()
	}
	return p.issueAccessToken(ctx, spaceID)
}

func (p *CloudPan) issueAccessToken(ctx context.Context, spaceID string) (cloudPanAccessToken, error) {
	p.mu.Lock()
	session := p.session
	p.mu.Unlock()
	if !session.valid() {
		// The stored user_token expired locally; try a silent campus
		// re-login before giving up, unless there is no session at all.
		if session.UserToken == "" || p.reloginSilent(ctx, session.UserToken) != nil {
			return cloudPanAccessToken{}, ErrCloudPanAuth
		}
		p.mu.Lock()
		session = p.session
		p.mu.Unlock()
		if spaceID == "" {
			spaceID = session.SpaceID
		}
	}
	if spaceID == "" {
		spaceID = session.SpaceID
	}
	values := url.Values{}
	values.Set("user_token", session.UserToken)
	values.Set("device_id", p.deviceID())
	endpoint := cloudPanOrigin + "/user/v1/space/1/personal?" + values.Encode()
	if spaceID != session.SpaceID {
		endpoint = fmt.Sprintf("%s/user/v1/space/1/token/%s?%s",
			cloudPanOrigin, url.PathEscape(spaceID), values.Encode())
	}
	var issued struct {
		AccessToken string `json:"accessToken"`
		LibraryID   string `json:"libraryId"`
		SpaceID     string `json:"spaceId"`
		ExpiresIn   int64  `json:"expiresIn"`
	}
	if err := p.do(ctx, http.MethodPost, endpoint, "{}", map[string]string{"Content-Type": "application/json"}, &issued); err != nil {
		if strings.Contains(err.Error(), "token is empty") || strings.Contains(err.Error(), "401") {
			return cloudPanAccessToken{}, ErrCloudPanAuth
		}
		return cloudPanAccessToken{}, err
	}
	if issued.AccessToken == "" {
		return cloudPanAccessToken{}, ErrCloudPanAuth
	}
	token := cloudPanAccessToken{
		Token:     issued.AccessToken,
		SpaceID:   firstNonEmpty(issued.SpaceID, spaceID),
		LibraryID: firstNonEmpty(issued.LibraryID, session.LibraryID),
		ExpiresAt: cloudPanAccessExpiry(time.Now(), issued.ExpiresIn),
	}
	p.mu.Lock()
	p.token = token
	p.mu.Unlock()
	return token, nil
}

func (p *CloudPan) List(ctx context.Context, requested, spaceID string) (CloudPanList, error) {
	token, err := p.accessToken(ctx, spaceID)
	if err != nil {
		return CloudPanList{}, err
	}
	clean := strings.Trim(requested, "/")
	values := url.Values{}
	values.Set("access_token", token.Token)
	values.Set("page", "1")
	values.Set("page_size", "200")
	values.Set("order_by", "name")
	values.Set("order_by_type", "asc")
	endpoint := fmt.Sprintf("%s/api/v1/directory/%s/%s/%s?%s", cloudPanOrigin,
		url.PathEscape(token.LibraryID), url.PathEscape(token.SpaceID), escapePanPath(clean), values.Encode())
	var payload struct {
		Contents []struct {
			Name             string   `json:"name"`
			Type             string   `json:"type"`
			Path             []string `json:"path"`
			Size             panInt64 `json:"size"`
			ContentType      string   `json:"contentType"`
			ModificationTime string   `json:"modificationTime"`
			AuthorityList    struct {
				CanDownload bool `json:"canDownload"`
				CanPreview  bool `json:"canPreview"`
			} `json:"authorityList"`
		} `json:"contents"`
		TotalNum int `json:"totalNum"`
	}
	if err := p.do(ctx, http.MethodGet, endpoint, "", nil, &payload); err != nil {
		return CloudPanList{}, err
	}
	list := CloudPanList{
		Path: clean, Files: []CloudPanFile{}, Total: payload.TotalNum,
		SpaceID: token.SpaceID, SpaceName: "个人空间",
	}
	if idx := strings.LastIndex(clean, "/"); idx >= 0 {
		list.Parent = clean[:idx]
	}
	for _, item := range payload.Contents {
		name := strings.TrimSpace(item.Name)
		if name == "" || name == "." {
			continue
		}
		full := name
		if clean != "" {
			full = clean + "/" + name
		}
		list.Files = append(list.Files, CloudPanFile{
			Name:        name,
			Path:        full,
			Directory:   strings.EqualFold(item.Type, "dir"),
			Size:        int64(item.Size),
			ContentType: item.ContentType,
			ModifiedAt:  item.ModificationTime,
			CanPreview:  item.AuthorityList.CanPreview || !item.AuthorityList.CanDownload,
			CanDownload: item.AuthorityList.CanDownload,
		})
	}
	sortCloudPanFiles(list.Files)
	return list, nil
}

// Preview resolves the COS presigned URL and streams it through the local proxy.
func (p *CloudPan) Preview(ctx context.Context, filePath, spaceID string) (DocumentContent, error) {
	token, err := p.accessToken(ctx, spaceID)
	if err != nil {
		return DocumentContent{}, err
	}
	clean := strings.Trim(filePath, "/")
	if clean == "" {
		return DocumentContent{}, errors.New("请选择要预览的文件")
	}
	values := url.Values{}
	values.Set("access_token", token.Token)
	values.Set("content_disposition", "inline")
	endpoint := fmt.Sprintf("%s/api/v1/file/%s/%s/%s?info&%s", cloudPanOrigin,
		url.PathEscape(token.LibraryID), url.PathEscape(token.SpaceID), escapePanPath(clean), values.Encode())
	var info struct {
		CosURL      string   `json:"cosUrl"`
		Size        panInt64 `json:"size"`
		ContentType string   `json:"contentType"`
	}
	if err := p.do(ctx, http.MethodGet, endpoint, "", nil, &info); err != nil {
		return DocumentContent{}, err
	}
	if err := validateCloudPanMediaURL(info.CosURL); err != nil {
		return DocumentContent{}, err
	}
	name := path.Base(clean)
	resource := p.media.AddProxyCached(info.CosURL, http.Header{}, nil, name, 2*time.Hour)
	format := formatOf(name, strings.TrimPrefix(path.Ext(name), "."), false)
	return DocumentContent{
		Title: name, Size: int64(info.Size), Format: format,
		ResourceURL: resource, ReadOnly: true, ModifiedAt: Now(),
	}, nil
}

// Download streams a file to the chosen local path.
func (p *CloudPan) Download(ctx context.Context, filePath, spaceID, target string) (string, error) {
	token, err := p.accessToken(ctx, spaceID)
	if err != nil {
		return "", err
	}
	clean := strings.Trim(filePath, "/")
	values := url.Values{}
	values.Set("access_token", token.Token)
	values.Set("content_disposition", "attachment")
	endpoint := fmt.Sprintf("%s/api/v1/file/%s/%s/%s?info&%s", cloudPanOrigin,
		url.PathEscape(token.LibraryID), url.PathEscape(token.SpaceID), escapePanPath(clean), values.Encode())
	var info struct {
		CosURL string `json:"cosUrl"`
	}
	if err := p.do(ctx, http.MethodGet, endpoint, "", nil, &info); err != nil {
		return "", err
	}
	if err := validateCloudPanMediaURL(info.CosURL); err != nil {
		return "", err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, info.CosURL, nil)
	if err != nil {
		return "", err
	}
	response, err := p.client.Do(request)
	if err != nil {
		return "", err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK && response.StatusCode != http.StatusPartialContent {
		return "", fmt.Errorf("下载失败：HTTP %d", response.StatusCode)
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return "", err
	}
	file, err := os.OpenFile(target, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
	if err != nil {
		return "", err
	}
	defer file.Close()
	written, err := io.Copy(file, response.Body)
	if err != nil {
		return "", err
	}
	return fmt.Sprint(written), nil
}

// Upload streams a local file into the given cloud folder.
// coFile 上传分三步：申请上传槽（PUT 空 body）→ 直传对象存储 → confirm 落库。
func (p *CloudPan) Upload(ctx context.Context, localPath, dir, spaceID string) (CloudPanFile, error) {
	token, err := p.accessToken(ctx, spaceID)
	if err != nil {
		return CloudPanFile{}, err
	}
	info, err := os.Stat(localPath)
	if err != nil {
		return CloudPanFile{}, fmt.Errorf("无法读取本地文件：%w", err)
	}
	if info.IsDir() {
		return CloudPanFile{}, errors.New("暂不支持上传文件夹")
	}
	file, err := os.Open(localPath)
	if err != nil {
		return CloudPanFile{}, fmt.Errorf("无法打开本地文件：%w", err)
	}
	defer file.Close()

	p.mu.Lock()
	userID := p.session.UserID
	p.mu.Unlock()

	clean := strings.Trim(dir, "/")
	name := filepath.Base(localPath)
	targetPath := name
	if clean != "" {
		targetPath = clean + "/" + name
	}
	userIDText := strconv.Itoa(userID)

	// 1. 申请上传槽：服务端返回对象存储地址、预签名头与 confirmKey。
	// A 401 here means the access_token died mid-flight: re-exchange once.
	var slot struct {
		Domain     string            `json:"domain"`
		Path       string            `json:"path"`
		Headers    map[string]string `json:"headers"`
		ConfirmKey string            `json:"confirmKey"`
	}
	for attempt := 0; ; attempt++ {
		slotValues := url.Values{}
		slotValues.Set("access_token", token.Token)
		slotValues.Set("user_id", userIDText)
		slotValues.Set("conflict_resolution_strategy", "rename")
		slotValues.Set("filesize", strconv.FormatInt(info.Size(), 10))
		slotEndpoint := fmt.Sprintf("%s/api/v1/file/%s/%s/%s?%s", cloudPanOrigin,
			url.PathEscape(token.LibraryID), url.PathEscape(token.SpaceID),
			escapePanPath(targetPath), slotValues.Encode())
		slotRequest, err := http.NewRequestWithContext(ctx, http.MethodPut, slotEndpoint, nil)
		if err != nil {
			return CloudPanFile{}, err
		}
		slotRequest.Header.Set("User-Agent", portalUserAgent)
		slotRequest.Header.Set("Accept", "application/json, text/plain, */*")
		slotRequest.Header.Set("Origin", cloudPanOrigin)
		slotRequest.Header.Set("Referer", cloudPanOrigin+"/")
		slotResponse, err := p.client.Do(slotRequest)
		if err != nil {
			return CloudPanFile{}, errors.New("上传失败：无法连接交大云盘")
		}
		slotData, _ := io.ReadAll(io.LimitReader(slotResponse.Body, 1<<20))
		slotResponse.Body.Close()
		if slotResponse.StatusCode == http.StatusUnauthorized && attempt == 0 {
			fresh, refreshErr := p.refreshAccessToken(ctx, token.Token)
			if refreshErr != nil {
				return CloudPanFile{}, ErrCloudPanAuth
			}
			token = fresh
			continue
		}
		if slotResponse.StatusCode == http.StatusUnauthorized || slotResponse.StatusCode == http.StatusForbidden {
			return CloudPanFile{}, ErrCloudPanAuth
		}
		if slotResponse.StatusCode >= 400 {
			return CloudPanFile{}, cloudPanUploadError(slotResponse.StatusCode, slotData)
		}
		if err := json.Unmarshal(slotData, &slot); err != nil || slot.Domain == "" || slot.Path == "" || slot.ConfirmKey == "" {
			return CloudPanFile{}, errors.New("交大云盘没有返回可用的上传地址")
		}
		break
	}
	cosURL := "https://" + slot.Domain + slot.Path
	if err := validateCloudPanMediaURL(cosURL); err != nil {
		return CloudPanFile{}, errors.New("交大云盘返回的上传地址不受信任")
	}

	// 2. 直传对象存储。
	progress := &cloudPanProgressReader{
		reader: file,
		total:  info.Size(),
		report: func(sent, total int64) {
			p.emit("cloudPan.upload.progress", map[string]any{
				"name": name, "sent": sent, "total": total,
			})
		},
	}
	progress.report(0, info.Size())
	putRequest, err := http.NewRequestWithContext(ctx, http.MethodPut, cosURL, progress)
	if err != nil {
		return CloudPanFile{}, err
	}
	for key, value := range slot.Headers {
		putRequest.Header.Set(key, value)
	}
	putRequest.ContentLength = info.Size()
	uploadClient := &http.Client{Timeout: 0}
	putResponse, err := uploadClient.Do(putRequest)
	if err != nil {
		if ctx.Err() != nil {
			return CloudPanFile{}, ctx.Err()
		}
		return CloudPanFile{}, errors.New("上传失败：对象存储连接中断")
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(putResponse.Body, 1<<20))
	putResponse.Body.Close()
	if putResponse.StatusCode >= 300 {
		return CloudPanFile{}, fmt.Errorf("上传失败：对象存储返回 HTTP %d", putResponse.StatusCode)
	}

	// 3. confirm 让文件出现在目录里。The upload itself can outlive the
	// access_token, so a 401 here re-exchanges and retries the confirm.
	var confirmData []byte
	for attempt := 0; ; attempt++ {
		confirmValues := url.Values{}
		confirmValues.Set("access_token", token.Token)
		confirmValues.Set("user_id", userIDText)
		confirmValues.Set("conflict_resolution_strategy", "rename")
		confirmEndpoint := fmt.Sprintf("%s/api/v1/file/%s/%s/%s?confirm&%s", cloudPanOrigin,
			url.PathEscape(token.LibraryID), url.PathEscape(token.SpaceID),
			url.PathEscape(slot.ConfirmKey), confirmValues.Encode())
		confirmRequest, err := http.NewRequestWithContext(ctx, http.MethodPost, confirmEndpoint, strings.NewReader("{}"))
		if err != nil {
			return CloudPanFile{}, err
		}
		confirmRequest.Header.Set("User-Agent", portalUserAgent)
		confirmRequest.Header.Set("Accept", "application/json, text/plain, */*")
		confirmRequest.Header.Set("Content-Type", "application/json")
		confirmRequest.Header.Set("Origin", cloudPanOrigin)
		confirmRequest.Header.Set("Referer", cloudPanOrigin+"/")
		confirmResponse, err := p.client.Do(confirmRequest)
		if err != nil {
			return CloudPanFile{}, errors.New("上传已发送，但确认落库失败，请刷新后查看")
		}
		confirmData, _ = io.ReadAll(io.LimitReader(confirmResponse.Body, 1<<20))
		confirmResponse.Body.Close()
		if confirmResponse.StatusCode == http.StatusUnauthorized && attempt == 0 {
			fresh, refreshErr := p.refreshAccessToken(ctx, token.Token)
			if refreshErr != nil {
				return CloudPanFile{}, ErrCloudPanAuth
			}
			token = fresh
			continue
		}
		if confirmResponse.StatusCode >= 400 {
			return CloudPanFile{}, cloudPanUploadError(confirmResponse.StatusCode, confirmData)
		}
		break
	}

	finalName := name
	var payload struct {
		Name             string   `json:"name"`
		Size             panInt64 `json:"size"`
		ContentType      string   `json:"contentType"`
		ModificationTime string   `json:"modificationTime"`
	}
	if err := json.Unmarshal(confirmData, &payload); err == nil && strings.TrimSpace(payload.Name) != "" {
		finalName = strings.TrimSpace(payload.Name)
	}
	finalPath := finalName
	if clean != "" {
		finalPath = clean + "/" + finalName
	}
	size := int64(payload.Size)
	if size <= 0 {
		size = info.Size()
	}
	p.emit("cloudPan.upload.progress", map[string]any{
		"name": finalName, "sent": size, "total": size, "done": true,
	})
	_ = p.refreshQuota(ctx)
	return CloudPanFile{
		Name:        finalName,
		Path:        finalPath,
		Size:        size,
		ContentType: payload.ContentType,
		ModifiedAt:  payload.ModificationTime,
		CanPreview:  true,
		CanDownload: true,
	}, nil
}

func cloudPanUploadError(status int, data []byte) error {
	var failure struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	}
	_ = json.Unmarshal(data, &failure)
	if failure.Message != "" {
		return fmt.Errorf("上传失败（%d）：%s", status, failure.Message)
	}
	return fmt.Errorf("上传失败：HTTP %d", status)
}

func (p *CloudPan) refreshQuota(ctx context.Context) error {
	p.mu.Lock()
	session := p.session
	p.mu.Unlock()
	if session.UserToken == "" {
		return nil
	}
	values := url.Values{}
	values.Set("user_token", session.UserToken)
	values.Set("device_id", p.deviceID())
	var quota struct {
		Capacity string `json:"capacity"`
		Size     string `json:"size"`
	}
	if err := p.do(ctx, http.MethodGet, cloudPanOrigin+"/user/v1/space/1?"+values.Encode(), "", nil, &quota); err != nil {
		return err
	}
	p.setState(func(state *CloudPanState) {
		state.UsedBytes = parseByteSize(quota.Size)
		state.TotalBytes = parseByteSize(quota.Capacity)
		state.LastSyncedAt = Now()
	})
	return nil
}

type cloudPanProgressReader struct {
	reader io.Reader
	total  int64
	sent   int64
	last   time.Time
	report func(sent, total int64)
}

func (r *cloudPanProgressReader) Read(buffer []byte) (int, error) {
	n, err := r.reader.Read(buffer)
	if n > 0 {
		r.sent += int64(n)
		now := time.Now()
		if now.Sub(r.last) > 200*time.Millisecond || err == io.EOF {
			r.last = now
			r.report(r.sent, r.total)
		}
	}
	return n, err
}

func (p *CloudPan) Logout() (CloudPanState, error) {
	// Serialize with silent re-login so it cannot resurrect the session.
	p.loginMu.Lock()
	defer p.loginMu.Unlock()
	p.mu.Lock()
	session := p.session
	p.session = cloudPanSession{}
	p.token = cloudPanAccessToken{}
	p.mu.Unlock()
	if session.UserToken != "" {
		values := url.Values{}
		values.Set("user_token", session.UserToken)
		values.Set("device_id", p.deviceID())
		_, _ = p.doOnce(context.Background(), p.client, http.MethodPost, cloudPanOrigin+"/user/v1/sign-out?"+values.Encode(), "{}",
			map[string]string{"Content-Type": "application/json"}, nil)
	}
	_ = p.secrets.Delete("cloudpan-session")
	p.setState(func(state *CloudPanState) {
		state.Connected = false
		state.Account = ""
		state.UsedBytes = 0
		state.TotalBytes = 0
		state.Error = ""
	})
	return p.State(), nil
}

func (p *CloudPan) Register(router *Router) {
	router.Handle("cloudPan.state", func([]json.RawMessage) (any, error) {
		return p.State(), nil
	})
	router.Handle("cloudPan.login", func([]json.RawMessage) (any, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		return p.Login(ctx)
	})
	router.Handle("cloudPan.list", func(args []json.RawMessage) (any, error) {
		filePath, _, _ := DecodeOptionalArg[string](args, 0)
		spaceID, _, _ := DecodeOptionalArg[string](args, 1)
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		return p.List(ctx, filePath, spaceID)
	})
	router.Handle("cloudPan.preview", func(args []json.RawMessage) (any, error) {
		filePath, err := DecodeArg[string](args, 0)
		if err != nil {
			return nil, err
		}
		spaceID, _, _ := DecodeOptionalArg[string](args, 1)
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		return p.Preview(ctx, filePath, spaceID)
	})
	router.Handle("cloudPan.download", func(args []json.RawMessage) (any, error) {
		filePath, err := DecodeArg[string](args, 0)
		if err != nil {
			return nil, err
		}
		target, err := DecodeArg[string](args, 1)
		if err != nil {
			return nil, err
		}
		spaceID, _, _ := DecodeOptionalArg[string](args, 2)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
		defer cancel()
		return p.Download(ctx, filePath, spaceID, target)
	})
	router.Handle("cloudPan.upload", func(args []json.RawMessage) (any, error) {
		localPath, err := DecodeArg[string](args, 0)
		if err != nil {
			return nil, err
		}
		dir, _, _ := DecodeOptionalArg[string](args, 1)
		spaceID, _, _ := DecodeOptionalArg[string](args, 2)
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Minute)
		defer cancel()
		return p.Upload(ctx, localPath, dir, spaceID)
	})
	router.Handle("cloudPan.logout", func([]json.RawMessage) (any, error) {
		return p.Logout()
	})
	p.registerTransferRoutes(router)
	p.registerShareRoutes(router)
	p.registerRecycleRoutes(router)
}

// validateCloudPanMediaURL keeps the presigned download host inside the university
// even if the drive API is coerced into returning something else.
var validateCloudPanMediaURL = func(raw string) error {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || parsed.Scheme != "https" {
		return errors.New("交大云盘返回的下载地址不受信任")
	}
	host := strings.ToLower(parsed.Hostname())
	if !strings.HasSuffix(host, ".sjtu.edu.cn") && !strings.HasSuffix(host, ".cofile.net") {
		return errors.New("交大云盘返回的下载地址不受信任")
	}
	return nil
}

// panInt64 accepts both 12345 and "12345"; the drive API mixes the two.
type panInt64 int64

func (v *panInt64) UnmarshalJSON(data []byte) error {
	trimmed := strings.TrimSpace(string(data))
	if trimmed == "null" || trimmed == `""` {
		*v = 0
		return nil
	}
	if strings.HasPrefix(trimmed, `"`) {
		var text string
		if err := json.Unmarshal(data, &text); err != nil {
			return err
		}
		parsed, err := strconv.ParseInt(strings.TrimSpace(text), 10, 64)
		if err != nil {
			return errors.New("交大云盘返回了无法解析的数值")
		}
		*v = panInt64(parsed)
		return nil
	}
	var number int64
	if err := json.Unmarshal(data, &number); err != nil {
		return err
	}
	*v = panInt64(number)
	return nil
}

func escapePanPath(value string) string {
	if value == "" {
		return ""
	}
	segments := strings.Split(value, "/")
	for index, segment := range segments {
		segments[index] = url.PathEscape(segment)
	}
	return strings.Join(segments, "/")
}

func sortCloudPanFiles(files []CloudPanFile) {
	for i := 1; i < len(files); i++ {
		for j := i; j > 0 && cloudPanLess(files[j], files[j-1]); j-- {
			files[j], files[j-1] = files[j-1], files[j]
		}
	}
}

func cloudPanLess(a, b CloudPanFile) bool {
	if a.Directory != b.Directory {
		return a.Directory
	}
	return strings.ToLower(a.Name) < strings.ToLower(b.Name)
}

func parseByteSize(value string) int64 {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return 0
	}
	var parsed int64
	for _, character := range trimmed {
		if character < '0' || character > '9' {
			return parsed
		}
		parsed = parsed*10 + int64(character-'0')
	}
	return parsed
}
