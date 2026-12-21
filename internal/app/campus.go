package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

var (
	ErrCampusAuth      = errors.New("校园登录已失效，请重新登录")
	ErrCampusTransient = errors.New("校园服务暂时不可用，请稍后重试")
)

type cookieRecord struct {
	Domain   string    `json:"domain"`
	Path     string    `json:"path"`
	Name     string    `json:"name"`
	Value    string    `json:"value"`
	Expires  time.Time `json:"expires,omitempty"`
	Secure   bool      `json:"secure"`
	HttpOnly bool      `json:"httpOnly"`
	HostOnly bool      `json:"hostOnly"`
}

type campusSnapshot struct {
	Cookies   []cookieRecord `json:"cookies"`
	UpdatedAt string         `json:"updatedAt"`
}

type CampusSession struct {
	mu        sync.Mutex
	cookies   map[string]cookieRecord
	updatedAt string
	secrets   *SecretStore
	emit      func(string, any)
	logger    *slog.Logger

	client         *http.Client
	redirectClient *http.Client

	// generation increments whenever the jAccount identity changes (login,
	// logout, account switch, backup restore). Modules that cache
	// campus-derived sessions compare it to drop stale snapshots.
	generation      atomic.Uint64
	authFingerprint string
	// cleared marks an explicit logout/restore-to-empty, distinguishing it
	// from a never-logged-in session whose jar may still receive JAAuth.
	cleared bool

	// Save pipeline: scheduleSave bumps saveGen and debounces; flushGen only
	// writes when its generation is still current, and saveMu serializes the
	// actual secret-store writes against Clear/Reload so a late timer can
	// never resurrect cleared or pre-restore cookies.
	saveMu    sync.Mutex
	saveTimer *time.Timer
	saveGen   uint64
	saveDirty bool

	// Renewal is singleflighted through renewMu. lastRenewSuccess drives the
	// success cooldown; failures back off separately instead of consuming
	// the cooldown up front.
	renewMu          sync.Mutex
	renewEpoch       atomic.Uint64
	lastRenewSuccess time.Time
	renewFailures    int
	renewRetryAfter  time.Time

	// clearProfile wipes the Edge login profile cookies on logout so the
	// next login cannot silently reuse the previous account. Injectable
	// for tests.
	clearProfile func() error
}

func NewCampusSession(secrets *SecretStore, emit func(string, any), logger *slog.Logger) *CampusSession {
	session := &CampusSession{
		cookies:      make(map[string]cookieRecord),
		secrets:      secrets,
		emit:         emit,
		logger:       logger,
		clearProfile: clearEdgeProfileCookies,
	}
	session.client = &http.Client{
		Jar:     session,
		Timeout: 30 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	session.redirectClient = &http.Client{
		Jar:     session,
		Timeout: 0,
	}
	var snapshot campusSnapshot
	if ok, err := secrets.Load("campus-session", &snapshot); err != nil {
		logger.Warn("load campus session", "error", err)
	} else if ok {
		for _, cookie := range snapshot.Cookies {
			session.cookies[cookieKey(cookie)] = cookie
		}
		session.updatedAt = snapshot.UpdatedAt
	}
	session.authFingerprint = session.authFingerprintLocked()
	return session
}

// Generation identifies the current jAccount identity. It changes on login,
// logout, account switch and backup restore, but not on ordinary session
// renewal, so campus-derived caches can key off it.
func (s *CampusSession) Generation() uint64 {
	return s.generation.Load()
}

// authFingerprintLocked hashes the live JAAuthCookie values. Caller holds mu
// (or the session is not yet shared).
func (s *CampusSession) authFingerprintLocked() string {
	now := time.Now()
	values := make([]string, 0, 2)
	for _, cookie := range s.cookies {
		if !strings.EqualFold(cookie.Name, "JAAuthCookie") || cookie.Value == "" {
			continue
		}
		if !cookie.Expires.IsZero() && cookie.Expires.Before(now) {
			continue
		}
		values = append(values, cookie.Domain+"\x00"+cookie.Value)
	}
	if len(values) == 0 {
		return ""
	}
	sort.Strings(values)
	sum := sha256.Sum256([]byte(strings.Join(values, "\x00")))
	return hex.EncodeToString(sum[:])
}

// noteIdentityLocked bumps the generation when the jAccount identity changed.
// Caller holds mu.
func (s *CampusSession) noteIdentityLocked() {
	fingerprint := s.authFingerprintLocked()
	if fingerprint != s.authFingerprint {
		s.authFingerprint = fingerprint
		s.generation.Add(1)
	}
}

func cookieKey(cookie cookieRecord) string {
	return strings.Join([]string{cookie.Domain, cookie.Path, cookie.Name}, "\x00")
}

func cookieHost(domain string) string {
	return strings.TrimPrefix(domain, ".")
}

func (s *CampusSession) SetCookies(requestURL *url.URL, cookies []*http.Cookie) {
	s.mu.Lock()
	changed := false
	loggedOut := s.cleared
	for _, cookie := range cookies {
		domain := cookie.Domain
		hostOnly := false
		if domain == "" {
			if requestURL == nil {
				continue
			}
			domain = requestURL.Hostname()
			hostOnly = true
		} else if !strings.HasPrefix(domain, ".") {
			hostOnly = true
		}
		if loggedOut && strings.EqualFold(cookie.Name, "JAAuthCookie") {
			// An in-flight renewal finishing after logout must not
			// resurrect the credential; logins go through Replace.
			continue
		}
		record := cookieRecord{
			Domain:   domain,
			Path:     cookie.Path,
			Name:     cookie.Name,
			Value:    cookie.Value,
			Secure:   cookie.Secure,
			HttpOnly: cookie.HttpOnly,
			HostOnly: hostOnly,
		}
		if record.Path == "" {
			record.Path = "/"
		}
		if cookie.Expires.After(time.Now()) {
			record.Expires = cookie.Expires
		}
		key := cookieKey(record)
		if cookie.MaxAge < 0 || (!cookie.Expires.IsZero() && cookie.Expires.Before(time.Now())) {
			if _, ok := s.cookies[key]; ok {
				delete(s.cookies, key)
				changed = true
			}
			continue
		}
		s.cookies[key] = record
		changed = true
	}
	if changed {
		s.updatedAt = Now()
		s.noteIdentityLocked()
	}
	s.mu.Unlock()
	if changed {
		s.scheduleSave()
		s.emitStatus()
	}
}

// CookieSnapshot returns every live cookie so an embedded WebView2 window can
// replay the campus login without asking the user to sign in again.
func (s *CampusSession) CookieSnapshot() []cookieRecord {
	now := time.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	result := make([]cookieRecord, 0, len(s.cookies))
	for _, record := range s.cookies {
		if !record.Expires.IsZero() && record.Expires.Before(now) {
			continue
		}
		result = append(result, record)
	}
	return result
}

func (s *CampusSession) Cookies(u *url.URL) []*http.Cookie {
	host := u.Hostname()
	secure := u.Scheme == "https"
	pathValue := u.Path
	if pathValue == "" {
		pathValue = "/"
	}
	now := time.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	result := make([]*http.Cookie, 0, len(s.cookies))
	for _, record := range s.cookies {
		if record.Expires.After(time.Time{}) && record.Expires.Before(now) {
			continue
		}
		if record.Secure && !secure {
			continue
		}
		domainHost := cookieHost(record.Domain)
		if record.HostOnly {
			if host != domainHost {
				continue
			}
		} else if host != domainHost && !strings.HasSuffix(host, "."+domainHost) {
			continue
		}
		if !strings.HasPrefix(pathValue, record.Path) {
			continue
		}
		result = append(result, &http.Cookie{
			Name:     record.Name,
			Value:    record.Value,
			Path:     record.Path,
			Domain:   record.Domain,
			Expires:  record.Expires,
			Secure:   record.Secure,
			HttpOnly: record.HttpOnly,
		})
	}
	return result
}

func (s *CampusSession) scheduleSave() {
	s.mu.Lock()
	s.saveGen++
	gen := s.saveGen
	s.saveDirty = true
	if s.saveTimer != nil {
		s.saveTimer.Stop()
	}
	s.saveTimer = time.AfterFunc(400*time.Millisecond, func() {
		if err := s.flushGen(gen); err != nil && s.logger != nil {
			s.logger.Warn("save campus session", "error", err)
		}
	})
	s.mu.Unlock()
}

// flushGen persists the current cookies if gen is still the latest save
// generation. A superseded generation (Clear, Reload or a newer schedule
// happened meanwhile) is dropped instead of overwriting newer state.
func (s *CampusSession) flushGen(gen uint64) error {
	s.saveMu.Lock()
	defer s.saveMu.Unlock()
	s.mu.Lock()
	if gen != s.saveGen || !s.saveDirty {
		s.mu.Unlock()
		return nil
	}
	cookies := make([]cookieRecord, 0, len(s.cookies))
	for _, cookie := range s.cookies {
		cookies = append(cookies, cookie)
	}
	updatedAt := s.updatedAt
	s.saveDirty = false
	s.mu.Unlock()
	if err := s.secrets.Save("campus-session", campusSnapshot{Cookies: cookies, UpdatedAt: updatedAt}); err != nil {
		s.mu.Lock()
		if gen == s.saveGen {
			s.saveDirty = true
		}
		s.mu.Unlock()
		return err
	}
	return nil
}

// Flush synchronously persists any pending debounced save. Shutdown calls it
// so a login completed just before quitting is not lost.
func (s *CampusSession) Flush() error {
	s.mu.Lock()
	if s.saveTimer != nil {
		s.saveTimer.Stop()
	}
	gen := s.saveGen
	s.mu.Unlock()
	return s.flushGen(gen)
}

// PrepareExternalReplace quiesces the save pipeline before the secret store
// is swapped underneath the session (backup restore): pending timers are
// invalidated and any in-flight save finishes first, so restored cookies
// cannot be overwritten by a pre-restore snapshot.
func (s *CampusSession) PrepareExternalReplace() {
	s.mu.Lock()
	s.saveGen++
	s.saveDirty = false
	if s.saveTimer != nil {
		s.saveTimer.Stop()
	}
	s.mu.Unlock()
	s.saveMu.Lock()
	s.saveMu.Unlock()
}

func (s *CampusSession) emitStatus() {
	if s.emit == nil {
		return
	}
	s.emit("campus.status", s.Status())
}

func (s *CampusSession) Status() map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	return map[string]any{
		"connected": s.authenticatedLocked(),
		"cookies":   len(s.cookies),
		"updatedAt": s.updatedAt,
	}
}

func (s *CampusSession) Connected() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.authenticatedLocked()
}

func (s *CampusSession) authenticatedLocked() bool {
	now := time.Now()
	active := make([]cookieRecord, 0, len(s.cookies))
	for _, cookie := range s.cookies {
		if cookie.Expires.After(time.Time{}) && cookie.Expires.Before(now) {
			continue
		}
		active = append(active, cookie)
	}
	return hasJAAuth(active)
}

// hasJAAuth reports whether a live jAccount credential is present. That alone
// is enough to silently renew site sessions, so it is the "connected" test;
// a missing or expired i.sjtu.edu.cn JSESSIONID must not force a re-login.
func hasJAAuth(cookies []cookieRecord) bool {
	for _, cookie := range cookies {
		if strings.EqualFold(cookie.Name, "JAAuthCookie") && cookie.Value != "" {
			return true
		}
	}
	return false
}

func (s *CampusSession) hasJAAuthNow() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.authenticatedLocked()
}

func (s *CampusSession) jsessionIDValue() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	for _, cookie := range s.cookies {
		if strings.EqualFold(cookie.Name, "JSESSIONID") &&
			strings.Contains(strings.ToLower(cookie.Domain), "i.sjtu.edu.cn") &&
			(cookie.Expires.IsZero() || cookie.Expires.After(now)) {
			return cookie.Value
		}
	}
	return ""
}

// hasCampusAuth is the stricter pair used while waiting for the Edge login
// window to finish, so the teaching-site session is captured too.
func hasCampusAuth(cookies []cookieRecord) bool {
	hasAuth := false
	hasSession := false
	for _, cookie := range cookies {
		name := strings.ToLower(cookie.Name)
		domain := strings.ToLower(cookie.Domain)
		if name == "jaauthcookie" && cookie.Value != "" {
			hasAuth = true
		}
		if name == "jsessionid" && cookie.Value != "" && strings.Contains(domain, "i.sjtu.edu.cn") {
			hasSession = true
		}
	}
	return hasAuth && hasSession
}

func cookieDomainForHeader(name string) string {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "jsessionid", "keepalive":
		return "i.sjtu.edu.cn"
	default:
		return ".sjtu.edu.cn"
	}
}

// Replace swaps in a fresh login and persists it synchronously: a login that
// only lives in the 400ms debounce window would be lost on quit.
func (s *CampusSession) Replace(cookies []cookieRecord) error {
	s.renewMu.Lock()
	defer s.renewMu.Unlock()
	s.mu.Lock()
	s.cookies = make(map[string]cookieRecord, len(cookies))
	for _, cookie := range cookies {
		if cookie.Path == "" {
			cookie.Path = "/"
		}
		cookie.HostOnly = !strings.HasPrefix(cookie.Domain, ".")
		s.cookies[cookieKey(cookie)] = cookie
	}
	s.updatedAt = Now()
	s.noteIdentityLocked()
	s.cleared = s.authFingerprint == ""
	s.saveGen++
	gen := s.saveGen
	s.saveDirty = true
	if s.saveTimer != nil {
		s.saveTimer.Stop()
	}
	s.mu.Unlock()
	err := s.flushGen(gen)
	s.emitStatus()
	if err != nil {
		return fmt.Errorf("登录状态保存失败：%w", err)
	}
	return nil
}

// Reload swaps the in-memory cookies for the stored ones, used after a backup
// restore replaced the secret store. The save pipeline is quiesced first so
// a pending pre-restore snapshot cannot overwrite the restored session.
func (s *CampusSession) Reload() {
	s.PrepareExternalReplace()
	s.saveMu.Lock()
	var snapshot campusSnapshot
	ok, err := s.secrets.Load("campus-session", &snapshot)
	if err != nil && s.logger != nil {
		s.logger.Warn("reload campus session", "error", err)
	}
	s.mu.Lock()
	s.cookies = make(map[string]cookieRecord)
	if ok {
		for _, cookie := range snapshot.Cookies {
			s.cookies[cookieKey(cookie)] = cookie
		}
		s.updatedAt = snapshot.UpdatedAt
	} else {
		s.updatedAt = ""
	}
	s.noteIdentityLocked()
	s.cleared = s.authFingerprint == ""
	s.mu.Unlock()
	s.saveMu.Unlock()
	s.emitStatus()
}

// Clear drops the login everywhere it lives: memory, the secret store and
// the Edge login profile (otherwise the next Edge login silently reuses the
// previous account). Pending debounced saves are invalidated first.
func (s *CampusSession) Clear() error {
	s.renewMu.Lock()
	defer s.renewMu.Unlock()
	s.mu.Lock()
	s.cookies = make(map[string]cookieRecord)
	s.updatedAt = ""
	s.noteIdentityLocked()
	s.cleared = true
	s.saveGen++
	s.saveDirty = false
	if s.saveTimer != nil {
		s.saveTimer.Stop()
	}
	s.mu.Unlock()
	s.saveMu.Lock()
	err := s.secrets.Delete("campus-session")
	s.saveMu.Unlock()
	s.emitStatus()
	if err != nil {
		return err
	}
	if s.clearProfile != nil {
		if profileErr := s.clearProfile(); profileErr != nil {
			if s.logger != nil {
				s.logger.Warn("clear edge login profile", "error", profileErr)
			}
			return fmt.Errorf("已退出登录，但清理登录窗口缓存失败，下次登录可能仍是原账号：%w", profileErr)
		}
	}
	return nil
}

func (s *CampusSession) ImportCookieHeader(text string) error {
	text = strings.TrimSpace(text)
	if text == "" {
		return errors.New("请粘贴 Cookie")
	}
	if strings.HasPrefix(text, "[") {
		var values []struct {
			Name     string  `json:"name"`
			Value    string  `json:"value"`
			Domain   string  `json:"domain"`
			Path     string  `json:"path"`
			Secure   bool    `json:"secure"`
			HTTPOnly bool    `json:"httpOnly"`
			Expires  float64 `json:"expires"`
		}
		if err := json.Unmarshal([]byte(text), &values); err == nil && len(values) > 0 {
			cookies := make([]cookieRecord, 0, len(values))
			for _, value := range values {
				domain := value.Domain
				if domain == "" || (strings.EqualFold(domain, ".sjtu.edu.cn") && cookieDomainForHeader(value.Name) == "i.sjtu.edu.cn") {
					domain = cookieDomainForHeader(value.Name)
				}
				record := cookieRecord{
					Domain:   domain,
					Path:     value.Path,
					Name:     value.Name,
					Value:    value.Value,
					Secure:   value.Secure,
					HttpOnly: value.HTTPOnly,
				}
				if record.Path == "" {
					record.Path = "/"
				}
				if value.Expires > 0 {
					record.Expires = time.Unix(int64(value.Expires), 0)
				}
				if record.Name != "" && strings.Contains(domain, "sjtu.edu.cn") {
					cookies = append(cookies, record)
				}
			}
			if len(cookies) == 0 {
				return errors.New("没有识别到交大 Cookie")
			}
			if err := validateCampusImport(cookies); err != nil {
				return err
			}
			return s.Replace(cookies)
		}
	}
	cookies := make([]cookieRecord, 0)
	for _, pair := range strings.Split(text, ";") {
		pair = strings.TrimSpace(pair)
		if pair == "" {
			continue
		}
		name, value, ok := strings.Cut(pair, "=")
		if !ok || strings.TrimSpace(name) == "" {
			continue
		}
		cookies = append(cookies, cookieRecord{
			Domain:   cookieDomainForHeader(name),
			Path:     "/",
			Name:     strings.TrimSpace(name),
			Value:    strings.TrimSpace(value),
			Secure:   true,
			HostOnly: false,
		})
	}
	if len(cookies) == 0 {
		return errors.New("Cookie 格式无法识别")
	}
	if err := validateCampusImport(cookies); err != nil {
		return err
	}
	return s.Replace(cookies)
}

func validateCampusImport(cookies []cookieRecord) error {
	// JAAuthCookie alone is enough: the first teaching-site request silently
	// renews the i.sjtu.edu.cn session from it.
	if hasJAAuth(cookies) {
		return nil
	}
	return errors.New("Cookie 缺少 JAAuthCookie，请从已登录教学网的浏览器复制完整 Cookie")
}

// Request 在会话失效时先用 jAccount 单点登录静默续期，再重试一次。
func (s *CampusSession) Request(ctx context.Context, method, rawURL string, headers map[string]string, body string) ([]byte, error) {
	epoch := s.renewEpoch.Load()
	data, err := s.doRequest(ctx, method, rawURL, headers, body)
	if !errors.Is(err, ErrCampusAuth) {
		return data, err
	}
	renewErr := s.renew(ctx, rawURL, epoch)
	if renewErr != nil && !errors.Is(renewErr, errRenewCooldown) {
		if s.logger != nil {
			s.logger.Warn("campus session renew skipped", "error", renewErr)
		}
		return nil, err
	}
	if renewErr == nil && s.logger != nil {
		s.logger.Info("campus session renewed", "url", rawURL)
	}
	return s.doRequest(ctx, method, rawURL, headers, body)
}

// RequestNoRenew performs a single attempt without the renew-and-replay
// step. Callers whose request body embeds session-bound tokens (exam CSRF)
// use it so a renewal never replays stale tokens; they renew explicitly and
// rebuild the request instead.
func (s *CampusSession) RequestNoRenew(ctx context.Context, method, rawURL string, headers map[string]string, body string) ([]byte, error) {
	return s.doRequest(ctx, method, rawURL, headers, body)
}

// RenewFor silently renews the site session for rawURL from the saved
// jAccount credential. A recent successful renewal counts as success.
func (s *CampusSession) RenewFor(ctx context.Context, rawURL string) error {
	err := s.renew(ctx, rawURL, s.renewEpoch.Load())
	if errors.Is(err, errRenewCooldown) {
		return nil
	}
	return err
}

const renewCooldown = 45 * time.Second

var (
	errRenewCooldown = errors.New("续期冷却中")
	errRenewBackoff  = errors.New("续期失败退避中")
)

// renew 用已保存的 jAccount Cookie 走一遍站点 SSO，换回新的站点会话。
// Concurrent callers singleflight on renewMu; a caller whose request started
// before the last successful renewal (epoch mismatch) reuses that renewal
// instead of starting another. Only successes consume the cooldown;
// failures back off briefly so a transient outage does not lock renewal out
// for the full cooldown, and network failures never clear the login.
func (s *CampusSession) renew(ctx context.Context, rawURL string, epoch uint64) error {
	if !s.hasJAAuthNow() {
		return errors.New("缺少 jAccount 登录态")
	}
	s.renewMu.Lock()
	defer s.renewMu.Unlock()
	if epoch != s.renewEpoch.Load() {
		return nil
	}
	now := time.Now()
	if !s.lastRenewSuccess.IsZero() && now.Sub(s.lastRenewSuccess) < renewCooldown {
		return errRenewCooldown
	}
	if now.Before(s.renewRetryAfter) {
		return errRenewBackoff
	}
	if err := s.renewLocked(ctx, rawURL); err != nil {
		s.renewFailures++
		backoff := 10 * time.Second << min(s.renewFailures-1, 3)
		s.renewRetryAfter = time.Now().Add(backoff)
		return err
	}
	s.lastRenewSuccess = time.Now()
	s.renewFailures = 0
	s.renewRetryAfter = time.Time{}
	s.renewEpoch.Add(1)
	return nil
}

func (s *CampusSession) renewLocked(ctx context.Context, rawURL string) error {
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return err
	}
	host := strings.ToLower(parsed.Hostname())
	timeoutCtx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()

	beforeSession := s.jsessionIDValue()
	var finalURL string
	var finalStatus int
	var followErr error
	if strings.Contains(host, "i.sjtu.edu.cn") {
		// 教学网必须先打开登录页拿到会话，再走 /jaccountlogin 才会下发新的 JSESSIONID。
		_, _, _ = s.follow(timeoutCtx, "https://i.sjtu.edu.cn/student/index.html")
		_, _, _ = s.follow(timeoutCtx, "https://i.sjtu.edu.cn/jaccountlogin")
		finalURL, finalStatus, followErr = s.follow(timeoutCtx, "https://i.sjtu.edu.cn/student/index.html")
	} else {
		finalURL, finalStatus, followErr = s.follow(timeoutCtx, parsed.Scheme+"://"+parsed.Host+"/")
	}
	if !s.hasJAAuthNow() {
		return errors.New("续期后 jAccount 登录态已消失")
	}
	if final, parseErr := url.Parse(finalURL); parseErr == nil &&
		strings.Contains(strings.ToLower(final.Hostname()), "jaccount.sjtu.edu.cn") {
		return errors.New("jAccount 登录已失效，续期被重定向到登录页")
	}
	if strings.Contains(host, "i.sjtu.edu.cn") {
		afterSession := s.jsessionIDValue()
		if afterSession == "" {
			return errors.New("续期后仍未取得教学网会话")
		}
		if afterSession != beforeSession && followErr == nil {
			return nil
		}
		// Same session id: only trust it if the teaching site itself
		// answers as logged in, not merely because a cookie still exists.
		if _, probeErr := s.doRequest(timeoutCtx, http.MethodGet,
			"https://i.sjtu.edu.cn/student/index.html",
			map[string]string{"Referer": "https://i.sjtu.edu.cn/"}, ""); probeErr != nil {
			return fmt.Errorf("续期后教学网验证未通过：%w", probeErr)
		}
		return nil
	}
	if followErr != nil {
		return followErr
	}
	if finalStatus == http.StatusUnauthorized || finalStatus == http.StatusForbidden {
		return errors.New("续期后站点仍拒绝访问")
	}
	return nil
}

// follow GETs target following redirects (cookies land in the session jar)
// and reports where the chain ended, so renewal can tell a live SSO bounce
// from being dumped on the jAccount login page.
func (s *CampusSession) follow(ctx context.Context, target string) (string, int, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return "", 0, err
	}
	request.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/155.0.0.0 Safari/537.36 Edg/155.0.0.0")
	request.Header.Set("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8")
	response, err := s.redirectClient.Do(request)
	if err != nil {
		return "", 0, err
	}
	defer response.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 512<<10))
	finalURL := target
	if response.Request != nil && response.Request.URL != nil {
		finalURL = response.Request.URL.String()
	}
	return finalURL, response.StatusCode, nil
}

func (s *CampusSession) doRequest(ctx context.Context, method, rawURL string, headers map[string]string, body string) ([]byte, error) {
	var reader io.Reader
	if body != "" {
		reader = strings.NewReader(body)
	}
	request, err := http.NewRequestWithContext(ctx, method, rawURL, reader)
	if err != nil {
		return nil, err
	}
	request.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/155.0.0.0 Safari/537.36 Edg/155.0.0.0")
	if request.Header.Get("Accept") == "" {
		request.Header.Set("Accept", "application/json, text/plain, */*")
	}
	for key, value := range headers {
		request.Header.Set(key, value)
	}
	response, err := s.client.Do(request)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("%w：%v", ErrCampusTransient, err)
	}
	defer response.Body.Close()
	status := response.StatusCode
	if status >= 300 && status < 400 || status == 401 || status == 403 {
		return nil, ErrCampusAuth
	}
	if status == 408 || status >= 500 {
		return nil, fmt.Errorf("%w（HTTP %d）", ErrCampusTransient, status)
	}
	if status != 200 {
		return nil, fmt.Errorf("校园服务返回 HTTP %d", status)
	}
	limited := io.LimitReader(response.Body, 32<<20)
	data, err := io.ReadAll(limited)
	if err != nil {
		return nil, fmt.Errorf("%w：响应中断", ErrCampusTransient)
	}
	return data, nil
}

func (s *CampusSession) RequestRaw(ctx context.Context, method, rawURL string, headers map[string]string, body string) (int, []byte, error) {
	var reader io.Reader
	if body != "" {
		reader = strings.NewReader(body)
	}
	request, err := http.NewRequestWithContext(ctx, method, rawURL, reader)
	if err != nil {
		return 0, nil, err
	}
	request.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/155.0.0.0 Safari/537.36 Edg/155.0.0.0")
	for key, value := range headers {
		request.Header.Set(key, value)
	}
	response, err := s.client.Do(request)
	if err != nil {
		return 0, nil, err
	}
	defer response.Body.Close()
	data, err := io.ReadAll(io.LimitReader(response.Body, 32<<20))
	return response.StatusCode, data, err
}

func (s *CampusSession) RedirectClient() *http.Client {
	return s.redirectClient
}

func (s *CampusSession) Test(ctx context.Context) (map[string]any, error) {
	if !s.Connected() {
		return map[string]any{"ok": false, "error": "尚未登录"}, nil
	}
	_, err := s.Request(ctx, http.MethodGet, "https://i.sjtu.edu.cn/kbcx/xskbcx_cxXsgrkbIndex.html?gnmkdm=N2151", map[string]string{
		"Referer": "https://i.sjtu.edu.cn/",
	}, "")
	if err != nil {
		if s.logger != nil {
			s.logger.Warn("campus test failed", "error", err)
		}
		return map[string]any{"ok": false, "error": err.Error()}, nil
	}
	if s.logger != nil {
		s.logger.Info("campus test ok")
	}
	return map[string]any{"ok": true}, nil
}

func (s *CampusSession) Login(ctx context.Context) (map[string]any, error) {
	if s.logger != nil {
		s.logger.Info("campus login starting")
	}
	cookies, err := edgeLogin(ctx, s.logger, func(phase string) {
		if s.emit != nil {
			s.emit("campus.login.progress", map[string]any{"phase": phase})
		}
	})
	if err != nil {
		return nil, err
	}
	if !hasJAAuth(cookies) {
		if s.logger != nil {
			s.logger.Warn("campus login incomplete", "cookies", len(cookies))
		}
		return nil, errors.New("没有取得完整的教学网登录状态（缺少 JAAuthCookie），请重新登录")
	}
	// Verify the harvested cookies against the teaching site before they
	// replace the saved session: a stale Edge profile can hand back dead
	// cookies, and overwriting a working login with them is worse than
	// failing this attempt. Only a definitive auth rejection blocks the
	// replace; a network hiccup keeps the fresh login.
	if verdict := verifyCandidateCookies(ctx, cookies); verdict == candidateAuthDead {
		if s.logger != nil {
			s.logger.Warn("campus login cookies rejected by teaching site")
		}
		return nil, errors.New("登录窗口返回的登录状态已被教学网拒绝（可能仍是旧账号缓存），已保留原登录状态，请重新登录")
	} else if verdict == candidateInconclusive && s.logger != nil {
		s.logger.Warn("campus login verification inconclusive, keeping fresh cookies")
	}
	if err := s.Replace(cookies); err != nil {
		return nil, err
	}
	if s.logger != nil {
		s.logger.Info("campus login completed", "cookies", len(cookies))
	}
	return s.Status(), nil
}

type candidateVerdict int

const (
	candidateOK candidateVerdict = iota
	candidateAuthDead
	candidateInconclusive
)

// verifyCandidateCookies probes the teaching site with candidate cookies in
// a throwaway jar, without touching the saved session.
func verifyCandidateCookies(ctx context.Context, cookies []cookieRecord) candidateVerdict {
	jar, err := cookiejar.New(nil)
	if err != nil {
		return candidateInconclusive
	}
	for _, cookie := range cookies {
		host := cookieHost(cookie.Domain)
		if host == "" {
			continue
		}
		target := &url.URL{Scheme: "https", Host: host, Path: "/"}
		jar.SetCookies(target, []*http.Cookie{{
			Name: cookie.Name, Value: cookie.Value, Path: "/",
			Domain: cookie.Domain, Secure: cookie.Secure, HttpOnly: cookie.HttpOnly,
		}})
	}
	probeCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	request, err := http.NewRequestWithContext(probeCtx, http.MethodGet,
		"https://i.sjtu.edu.cn/student/index.html", nil)
	if err != nil {
		return candidateInconclusive
	}
	request.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/155.0.0.0 Safari/537.36 Edg/155.0.0.0")
	request.Header.Set("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8")
	client := &http.Client{Jar: jar, Timeout: 20 * time.Second}
	response, err := client.Do(request)
	if err != nil {
		return candidateInconclusive
	}
	defer response.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 256<<10))
	if response.Request != nil && response.Request.URL != nil &&
		strings.Contains(strings.ToLower(response.Request.URL.Hostname()), "jaccount.sjtu.edu.cn") {
		return candidateAuthDead
	}
	switch {
	case response.StatusCode == http.StatusOK:
		return candidateOK
	case response.StatusCode == http.StatusUnauthorized || response.StatusCode == http.StatusForbidden:
		return candidateAuthDead
	default:
		return candidateInconclusive
	}
}

func (s *CampusSession) Logout() error {
	return s.Clear()
}

func (s *CampusSession) Register(router *Router) {
	router.Handle("campus.status", func([]json.RawMessage) (any, error) {
		return s.Status(), nil
	})
	router.Handle("campus.test", func([]json.RawMessage) (any, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
		defer cancel()
		return s.Test(ctx)
	})
	router.Handle("campus.login", func([]json.RawMessage) (any, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 6*time.Minute)
		defer cancel()
		return s.Login(ctx)
	})
	router.Handle("campus.logout", func([]json.RawMessage) (any, error) {
		err := s.Logout()
		return s.Status(), err
	})
	router.Handle("campus.importCookies", func(args []json.RawMessage) (any, error) {
		text, err := DecodeArg[string](args, 0)
		if err != nil {
			return nil, err
		}
		if err := s.ImportCookieHeader(text); err != nil {
			return nil, err
		}
		return s.Status(), nil
	})
}
