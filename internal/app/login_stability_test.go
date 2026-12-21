package app

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func newCampusForTest(t *testing.T) (*CampusSession, *SecretStore) {
	t.Helper()
	secrets, err := NewSecretStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	session := NewCampusSession(secrets, nil, nil)
	session.clearProfile = func() error { return nil }
	return session, secrets
}

func jaAuthCookie(value string) cookieRecord {
	return cookieRecord{Domain: ".sjtu.edu.cn", Path: "/", Name: "JAAuthCookie", Value: value}
}

func TestCampusConnectedWithJAAuthOnlyAndGeneration(t *testing.T) {
	session, _ := newCampusForTest(t)
	gen0 := session.Generation()
	if err := session.Replace([]cookieRecord{jaAuthCookie("alice")}); err != nil {
		t.Fatal(err)
	}
	if !session.Connected() {
		t.Fatal("JAAuthCookie alone must count as connected (renewable)")
	}
	gen1 := session.Generation()
	if gen1 == gen0 {
		t.Fatal("login must bump generation")
	}
	// Ordinary session renewal (new JSESSIONID) keeps the identity.
	target, _ := url.Parse("https://i.sjtu.edu.cn/")
	session.SetCookies(target, []*http.Cookie{{Name: "JSESSIONID", Value: "s1", Path: "/"}})
	if session.Generation() != gen1 {
		t.Fatal("JSESSIONID renewal must not bump generation")
	}
	if err := session.Replace([]cookieRecord{jaAuthCookie("bob")}); err != nil {
		t.Fatal(err)
	}
	if session.Generation() == gen1 {
		t.Fatal("account switch must bump generation")
	}
	gen2 := session.Generation()
	if err := session.Clear(); err != nil {
		t.Fatal(err)
	}
	if session.Connected() || session.Generation() == gen2 {
		t.Fatal("logout must disconnect and bump generation")
	}
}

func TestCampusImportJAAuthOnly(t *testing.T) {
	session, _ := newCampusForTest(t)
	if err := session.ImportCookieHeader("JAAuthCookie=abc"); err != nil {
		t.Fatalf("JAAuth-only import rejected: %v", err)
	}
	if !session.Connected() {
		t.Fatal("JAAuth-only import must report connected")
	}
}

func TestCampusReplacePersistsSynchronouslyAndFlush(t *testing.T) {
	session, secrets := newCampusForTest(t)
	if err := session.Replace([]cookieRecord{jaAuthCookie("alice")}); err != nil {
		t.Fatal(err)
	}
	var snapshot campusSnapshot
	ok, err := secrets.Load("campus-session", &snapshot)
	if err != nil || !ok || len(snapshot.Cookies) != 1 {
		t.Fatalf("Replace must persist immediately: ok=%v err=%v cookies=%d", ok, err, len(snapshot.Cookies))
	}
	target, _ := url.Parse("https://i.sjtu.edu.cn/")
	session.SetCookies(target, []*http.Cookie{{Name: "JSESSIONID", Value: "s1", Path: "/"}})
	if err := session.Flush(); err != nil {
		t.Fatal(err)
	}
	ok, err = secrets.Load("campus-session", &snapshot)
	if err != nil || !ok || len(snapshot.Cookies) != 2 {
		t.Fatalf("Flush must persist pending save: ok=%v err=%v cookies=%d", ok, err, len(snapshot.Cookies))
	}
}

func TestCampusClearAndReloadBeatPendingSave(t *testing.T) {
	session, secrets := newCampusForTest(t)
	if err := session.Replace([]cookieRecord{jaAuthCookie("alice")}); err != nil {
		t.Fatal(err)
	}
	target, _ := url.Parse("https://i.sjtu.edu.cn/")
	session.SetCookies(target, []*http.Cookie{{Name: "JSESSIONID", Value: "s1", Path: "/"}})
	if err := session.Clear(); err != nil {
		t.Fatal(err)
	}
	time.Sleep(600 * time.Millisecond)
	if secrets.Exists("campus-session") {
		t.Fatal("pending debounced save resurrected cleared session")
	}

	// Reload (backup restore) must not be overwritten by a pending save.
	if err := session.Replace([]cookieRecord{jaAuthCookie("alice")}); err != nil {
		t.Fatal(err)
	}
	session.SetCookies(target, []*http.Cookie{{Name: "JSESSIONID", Value: "stale", Path: "/"}})
	restored := campusSnapshot{Cookies: []cookieRecord{jaAuthCookie("restored")}, UpdatedAt: Now()}
	if err := secrets.Save("campus-session", restored); err != nil {
		t.Fatal(err)
	}
	session.Reload()
	time.Sleep(600 * time.Millisecond)
	var snapshot campusSnapshot
	ok, err := secrets.Load("campus-session", &snapshot)
	if err != nil || !ok || len(snapshot.Cookies) != 1 || snapshot.Cookies[0].Value != "restored" {
		t.Fatalf("pending save overwrote restored session: %+v err=%v", snapshot, err)
	}
	if !session.Connected() {
		t.Fatal("restored session must be connected")
	}
}

func TestCampusRenewSingleflightCooldownAndBackoff(t *testing.T) {
	var hits atomic.Int64
	var status atomic.Int64
	status.Store(http.StatusOK)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		time.Sleep(80 * time.Millisecond)
		w.WriteHeader(int(status.Load()))
	}))
	defer server.Close()

	session, _ := newCampusForTest(t)
	if err := session.Replace([]cookieRecord{jaAuthCookie("alice")}); err != nil {
		t.Fatal(err)
	}
	epoch := session.renewEpoch.Load()
	var wg sync.WaitGroup
	errs := make([]error, 8)
	for i := range errs {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			errs[i] = session.renew(context.Background(), server.URL+"/api", epoch)
		}(i)
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			t.Fatalf("concurrent renew: %v", err)
		}
	}
	if hits.Load() != 1 {
		t.Fatalf("renew must singleflight, hits=%d", hits.Load())
	}
	// Success cooldown: a fresh epoch still cannot renew again immediately.
	if err := session.renew(context.Background(), server.URL+"/api", session.renewEpoch.Load()); !errors.Is(err, errRenewCooldown) {
		t.Fatalf("expected cooldown, got %v", err)
	}
	if hits.Load() != 1 {
		t.Fatalf("cooldown must not hit network, hits=%d", hits.Load())
	}

	// Failure backoff is separate and shorter than the success cooldown.
	session.lastRenewSuccess = time.Time{}
	status.Store(http.StatusForbidden)
	if err := session.renew(context.Background(), server.URL+"/api", session.renewEpoch.Load()); err == nil {
		t.Fatal("403 renew must fail")
	}
	if err := session.renew(context.Background(), server.URL+"/api", session.renewEpoch.Load()); !errors.Is(err, errRenewBackoff) {
		t.Fatalf("expected backoff, got %v", err)
	}
	if hits.Load() != 2 {
		t.Fatalf("backoff must not hit network, hits=%d", hits.Load())
	}
	if !session.Connected() {
		t.Fatal("failed renewal must not clear the login")
	}
}

func TestCloudPanExpiryTrustsServer(t *testing.T) {
	now := time.Now()
	if got := cloudPanUserExpiry(now, 60); !got.Equal(now.Add(time.Minute)) {
		t.Fatalf("user expiry floored: %v", got)
	}
	if got := cloudPanUserExpiry(now, 0); !got.Equal(now.Add(time.Hour)) {
		t.Fatalf("user expiry fallback: %v", got)
	}
	if got := cloudPanAccessExpiry(now, 30); got.After(now.Add(30 * time.Second)) {
		t.Fatalf("access expiry exceeds granted life: %v", got)
	}
	if got := cloudPanAccessExpiry(now, 1800); !got.Equal(now.Add(1740 * time.Second)) {
		t.Fatalf("access expiry margin: %v", got)
	}
}

func TestCloudPan401RefreshesAccessTokenOnce(t *testing.T) {
	var issueCalls atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.Contains(r.URL.Path, "/user/v1/space/1/personal"):
			issueCalls.Add(1)
			_, _ = w.Write([]byte(`{"accessToken":"fresh","spaceId":"space","libraryId":"library","expiresIn":1800}`))
		case strings.Contains(r.URL.Path, "/api/v1/directory/"):
			if r.URL.Query().Get("access_token") != "fresh" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_, _ = w.Write([]byte(`{"contents":[],"totalNum":0}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()
	oldOrigin := cloudPanOrigin
	cloudPanOrigin = server.URL
	defer func() { cloudPanOrigin = oldOrigin }()

	db, err := OpenStore(filepath.Join(t.TempDir(), "pan.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	secrets, err := NewSecretStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	pan := &CloudPan{
		db: db, secrets: secrets, client: server.Client(),
		emit: func(string, any) {},
		session: cloudPanSession{
			UserToken: "user", SpaceID: "space", LibraryID: "library",
			ExpiresAt: time.Now().Add(time.Hour),
		},
		token: cloudPanAccessToken{
			Token: "stale", SpaceID: "space", LibraryID: "library",
			ExpiresAt: time.Now().Add(time.Hour),
		},
	}
	list, err := pan.List(context.Background(), "", "")
	if err != nil {
		t.Fatalf("List after 401 refresh: %v", err)
	}
	if list.SpaceID != "space" || issueCalls.Load() != 1 {
		t.Fatalf("list=%+v issueCalls=%d", list, issueCalls.Load())
	}
}

func TestExamPayloadGuard(t *testing.T) {
	if _, err := validateExamPayload([]byte(`{"items":[],"totalResult":0}`), 3); err == nil {
		t.Fatal("empty items with existing exams must be rejected")
	}
	if _, err := validateExamPayload([]byte(`{"totalResult":2}`), 0); err == nil {
		t.Fatal("absent items must be rejected")
	}
	if _, err := validateExamPayload([]byte(`{"items":[],"totalResult":2}`), 0); err == nil {
		t.Fatal("empty items with totalResult>0 must be rejected")
	}
	if _, err := validateExamPayload([]byte(`{"items":[],"totalResult":0}`), 0); err != nil {
		t.Fatalf("genuinely empty first sync must pass: %v", err)
	}
	items, err := validateExamPayload([]byte(`{"items":[{"kcmc":"数学"}],"totalResult":1}`), 3)
	if err != nil || len(items) != 1 {
		t.Fatalf("valid payload: items=%v err=%v", items, err)
	}
}

func TestShare401SilentReloginRetry(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Header.Get("Auth") != "fresh" {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"success":false,"message":"unauthorized"}`))
			return
		}
		_, _ = w.Write([]byte(`{"success":true,"data":[]}`))
	}))
	defer server.Close()
	useShareBase(t, server.URL)
	share, _ := newShareForTest(t, "stale")
	share.campusLogin = func(context.Context) (string, error) { return "fresh", nil }
	if _, err := share.Banners(context.Background()); err != nil {
		t.Fatalf("401 must silent-relogin and retry: %v", err)
	}
	if !share.State().LoggedIn {
		t.Fatal("share must be logged in after relogin")
	}
}

func TestShuiyuanKeyFallbackIdentityCheck(t *testing.T) {
	var latestHits atomic.Int64
	campusUser := "bob"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/session/current.json":
			if r.Header.Get("User-Api-Key") != "" {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			_, _ = fmt.Fprintf(w, `{"current_user":{"username":%q}}`, campusUser)
		case "/auth/jaccount":
			_, _ = w.Write([]byte(`ok`))
		case "/latest.json":
			if r.Header.Get("User-Api-Key") != "" {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			latestHits.Add(1)
			_, _ = w.Write([]byte(`{"topic_list":{"topics":[]},"users":[]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()
	oldOrigin := shuiyuanOrigin
	shuiyuanOrigin = server.URL
	defer func() { shuiyuanOrigin = oldOrigin }()

	secrets, err := NewSecretStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := secrets.Save("shuiyuan-key", ShuiyuanCredential{
		Key: "dead-key", ClientID: "client", Username: "alice", BoundAt: Now(),
	}); err != nil {
		t.Fatal(err)
	}
	campus, _ := newCampusForTest(t)
	if err := campus.Replace([]cookieRecord{jaAuthCookie("alice")}); err != nil {
		t.Fatal(err)
	}
	shuiyuan := NewShuiyuan(secrets, nil, campus, func(string, any) {})
	shuiyuan.client = server.Client()

	if _, err := shuiyuan.request(http.MethodGet, "/latest.json", nil); !errors.Is(err, ErrShuiyuanAuth) {
		t.Fatalf("identity mismatch must refuse fallback, got %v", err)
	}
	if latestHits.Load() != 0 {
		t.Fatal("request must not execute under a different identity")
	}

	campusUser = "alice"
	shuiyuan.clearCampusClient()
	if _, err := shuiyuan.request(http.MethodGet, "/latest.json", nil); err != nil {
		t.Fatalf("same-identity fallback must succeed: %v", err)
	}
	if latestHits.Load() != 1 {
		t.Fatalf("latest hits=%d", latestHits.Load())
	}
}

func TestCourse403KeepsSession401Clears(t *testing.T) {
	var status atomic.Int64
	status.Store(http.StatusForbidden)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(int(status.Load()))
		_, _ = w.Write([]byte(`{"error":"blocked"}`))
	}))
	defer server.Close()
	oldBase, oldOrigin := courseAPIBase, courseOrigin
	courseAPIBase = server.URL + "/api"
	courseOrigin = server.URL + "/"
	defer func() { courseAPIBase, courseOrigin = oldBase, oldOrigin }()

	secrets, err := NewSecretStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := secrets.Save(courseSecret, courseSession{User: &CourseUser{ID: 1, Username: "alice"}}); err != nil {
		t.Fatal(err)
	}
	jar, _ := cookiejar.New(nil)
	course := &CourseCommunity{
		secrets: secrets, jar: jar,
		client: &http.Client{Jar: jar, Timeout: 5 * time.Second},
		user:   &CourseUser{ID: 1, Username: "alice"},
		gen:    1,
	}
	if _, err := course.Hot(context.Background(), "week", 6); err == nil {
		t.Fatal("403 must error")
	}
	if !course.State().LoggedIn || !secrets.Exists(courseSecret) {
		t.Fatal("403 must not delete the saved session")
	}
	status.Store(http.StatusUnauthorized)
	if _, err := course.Hot(context.Background(), "week", 6); !errors.Is(err, errCourseAuth) {
		t.Fatalf("401 must be auth error, got %v", err)
	}
	if course.State().LoggedIn || secrets.Exists(courseSecret) {
		t.Fatal("401 must clear the session")
	}
}

func TestMailAuthBreaker(t *testing.T) {
	mail := &Mail{}
	credential := &MailCredential{Address: "a@sjtu.edu.cn", Password: "wrong"}
	now := time.Now()
	if err := mail.checkMailAuthBreaker(credential, now); err != nil {
		t.Fatal(err)
	}
	mail.recordMailAuthFailure(credential, now)
	if err := mail.checkMailAuthBreaker(credential, now.Add(30*time.Second)); !errors.Is(err, errMailAuthBlocked) {
		t.Fatalf("breaker must block during cooldown, got %v", err)
	}
	if err := mail.checkMailAuthBreaker(credential, now.Add(2*time.Minute)); err != nil {
		t.Fatalf("breaker must reopen after cooldown: %v", err)
	}
	mail.recordMailAuthFailure(credential, now.Add(2*time.Minute))
	if err := mail.checkMailAuthBreaker(credential, now.Add(5*time.Minute)); !errors.Is(err, errMailAuthBlocked) {
		t.Fatal("second failure must back off longer")
	}
	changed := &MailCredential{Address: "a@sjtu.edu.cn", Password: "new-password"}
	if err := mail.checkMailAuthBreaker(changed, now.Add(5*time.Minute)); err != nil {
		t.Fatalf("new credentials must reset breaker: %v", err)
	}
	if mailAuthCooldown(1) != time.Minute || mailAuthCooldown(99) != time.Hour {
		t.Fatal("cooldown schedule changed")
	}
}

func TestCanvasAPI401RefreshAndRetry(t *testing.T) {
	var selfHits atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/api/v1/courses"):
			_, _ = w.Write([]byte(`[]`))
		case r.URL.Path == "/login/openid_connect":
			w.Header().Set("Location", "/")
			w.WriteHeader(http.StatusFound)
		case r.URL.Path == "/api/v1/users/self":
			if selfHits.Add(1) == 1 {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_, _ = w.Write([]byte(`{"id":1}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()
	t.Setenv("SJTU_CANVAS_BASE", server.URL+"/api/v1")

	campus, secrets := newCampusForTest(t)
	if err := campus.Replace([]cookieRecord{jaAuthCookie("alice")}); err != nil {
		t.Fatal(err)
	}
	canvas := NewCanvas(nil, Paths{}, secrets, nil, campus, func(string, any) {})
	client := &canvasClient{
		base: canvasAPIBase(), origin: canvasOrigin(),
		http: server.Client(), owner: canvas,
		campusGen: campus.Generation(), seq: canvas.seq.Add(1),
	}
	canvas.campusCli = client
	data, _, err := client.doGet(canvasAPIBase() + "/users/self")
	if err != nil {
		t.Fatalf("401 must rebuild SSO and retry: %v", err)
	}
	if string(data) != `{"id":1}` || selfHits.Load() != 2 {
		t.Fatalf("data=%s hits=%d", data, selfHits.Load())
	}
}

func TestClassroomTokenGenerationAndLoginReuse(t *testing.T) {
	campus, _ := newCampusForTest(t)
	if err := campus.Replace([]cookieRecord{jaAuthCookie("alice")}); err != nil {
		t.Fatal(err)
	}
	classroom := NewClassroom(nil, campus, nil, func(string, any) {})
	classroom.setToken("jwt-alice")
	if classroom.token() != "jwt-alice" {
		t.Fatal("token must be served for current identity")
	}
	// A concurrent refresher already replaced the stale token: reuse it
	// without another login round-trip.
	if err := classroom.loginVideo(context.Background(), "stale"); err != nil {
		t.Fatalf("loginVideo must reuse refreshed token: %v", err)
	}
	if err := campus.Replace([]cookieRecord{jaAuthCookie("bob")}); err != nil {
		t.Fatal(err)
	}
	if classroom.token() != "" {
		t.Fatal("JWT from previous campus identity must not be served")
	}
}
