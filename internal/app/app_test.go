package app

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestDPAPIRoundTrip(t *testing.T) {
	original := []byte("canvas-token-测试-1234567890")
	sealed, err := protectBytes(original)
	if err != nil {
		t.Fatalf("protect: %v", err)
	}
	if bytes.Equal(sealed, original) {
		t.Fatal("sealed content should differ")
	}
	plain, err := unprotectBytes(sealed)
	if err != nil {
		t.Fatalf("unprotect: %v", err)
	}
	if !bytes.Equal(plain, original) {
		t.Fatalf("round trip mismatch: %q", plain)
	}
}

func TestSemesterParams(t *testing.T) {
	xnm, xqm := semesterParams("2026-2027-2")
	if xnm != "2026" || xqm != "12" {
		t.Fatalf("semester params: %s %s", xnm, xqm)
	}
	if _, xqm := semesterParams("2026-2027-1"); xqm != "3" {
		t.Fatalf("semester term: %s", xqm)
	}
}

// 课程数据已改为读取交我办日历（school_events），这里固定住口径：
// 只取「课程」日历且落在区间内的事件，其他日历（考试/会议/私人）不应混进今日课程。
func TestTimetableQueryUsesSchoolCalendar(t *testing.T) {
	db, err := OpenStore(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	insert := `INSERT INTO school_events (id, title, start_at, end_at, location, calendar_name, synced_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)`
	for _, row := range [][]any{
		{"c1", "高等数学I", "2026-11-13T02:00:00Z", "2026-11-13T03:40:00Z", "东上院101", "课程", "2026-11-13T00:00:00Z"},
		{"e1", "期末考试", "2026-11-13T05:00:00Z", "2026-11-13T07:00:00Z", nil, "考试", "2026-11-13T00:00:00Z"},
		{"c2", "明天的课", "2026-11-14T02:00:00Z", "2026-11-14T03:40:00Z", nil, "课程", "2026-11-13T00:00:00Z"},
	} {
		if _, err := db.Exec(insert, row...); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}

	timetable := NewTimetable(db, nil)
	result, err := timetable.Query("2026-11-13T00:00:00Z", "2026-11-14T00:00:00Z", "")
	if err != nil {
		t.Fatal(err)
	}
	items, _ := result["items"].([]map[string]any)
	if len(items) != 1 {
		t.Fatalf("期望只返回 1 门当天课程，实际 %d 条：%#v", len(items), items)
	}
	if items[0]["title"] != "高等数学I" || items[0]["source"] != "course" {
		t.Fatalf("课程字段不正确：%#v", items[0])
	}
	if items[0]["location"] != "东上院101" {
		t.Fatalf("教室丢失：%#v", items[0]["location"])
	}
}

func TestSettingsValidation(t *testing.T) {
	dir := t.TempDir()
	db, err := OpenStore(filepath.Join(dir, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	settings, err := NewSettings(db, nil)
	if err != nil {
		t.Fatal(err)
	}
	if settings.State().Theme != "system" {
		t.Fatalf("default theme: %s", settings.State().Theme)
	}
	if err := settings.Set("theme", "dark"); err != nil {
		t.Fatal(err)
	}
	if settings.State().Theme != "dark" {
		t.Fatalf("theme not set")
	}
	if err := settings.Set("fontSize", 99); err == nil {
		t.Fatal("font size should be rejected")
	}
	if err := settings.Set("lastView", "mail"); err != nil {
		t.Fatal(err)
	}
	if settings.State().LastView != "mail" {
		t.Fatalf("last view: %s", settings.State().LastView)
	}
}

func TestCampusHostOnlyCookie(t *testing.T) {
	secrets, err := NewSecretStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	session := NewCampusSession(secrets, nil, nil)
	iURL, _ := url.Parse("https://i.sjtu.edu.cn/kbcx/xskbcx_cxXsgrkb.html")
	otherURL, _ := url.Parse("https://v.sjtu.edu.cn/")
	session.SetCookies(iURL, []*http.Cookie{{Name: "JSESSIONID", Value: "abc", Path: "/"}})
	if len(session.Cookies(iURL)) != 1 {
		t.Fatalf("host-only cookie should be sent to i.sjtu.edu.cn, got %d", len(session.Cookies(iURL)))
	}
	if len(session.Cookies(otherURL)) != 0 {
		t.Fatalf("host-only cookie should not be sent to v.sjtu.edu.cn")
	}
	session.SetCookies(otherURL, []*http.Cookie{{Name: "JAAuthCookie", Value: "xyz", Domain: ".sjtu.edu.cn", Path: "/"}})
	if len(session.Cookies(otherURL)) != 1 {
		t.Fatalf("domain cookie should be sent to v.sjtu.edu.cn")
	}
	if len(session.Cookies(iURL)) != 2 {
		t.Fatalf("domain cookie should be sent to i.sjtu.edu.cn, got %d", len(session.Cookies(iURL)))
	}
}

func TestMediaServerRange(t *testing.T) {
	server, err := NewMediaServer()
	if err != nil {
		t.Fatal(err)
	}
	defer server.Stop()
	parsed, err := url.Parse(server.BaseURL())
	if err != nil {
		t.Fatal(err)
	}
	port, _ := strconv.Atoi(parsed.Port())
	if _, blocked := blockedWebViewPorts[port]; blocked {
		t.Fatalf("media server bound to WebView-blocked port %d", port)
	}
	raw := server.AddBytes([]byte("hello world"), "hello.txt", "text/plain", time.Hour)
	response, err := http.Get(raw)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(response.Body)
	_ = response.Body.Close()
	if string(body) != "hello world" {
		t.Fatalf("body: %s", body)
	}
	request, _ := http.NewRequest(http.MethodGet, raw, nil)
	request.Header.Set("Range", "bytes=0-4")
	rangeResponse, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	rangeBody, _ := io.ReadAll(rangeResponse.Body)
	_ = rangeResponse.Body.Close()
	if rangeResponse.StatusCode != http.StatusPartialContent || string(rangeBody) != "hello" {
		t.Fatalf("range: %d %q", rangeResponse.StatusCode, rangeBody)
	}
}

func TestCanvasPagination(t *testing.T) {
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Query().Get("page") == "2" {
			_, _ = w.Write([]byte(`[{"id":2,"name":"课程 2"}]`))
			return
		}
		w.Header().Set("Link", fmt.Sprintf(`<%s/api/v1/courses?page=2&per_page=50>; rel="next"`, server.URL))
		_, _ = w.Write([]byte(`[{"id":1,"name":"课程 1"}]`))
	}))
	defer server.Close()
	t.Setenv("SJTU_CANVAS_BASE", server.URL+"/api/v1")
	client := &canvasClient{
		base:   server.URL + "/api/v1",
		origin: server.URL,
		token:  "test",
		http:   server.Client(),
	}
	items, err := client.getAll("/courses", nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 2 {
		t.Fatalf("pagination returned %d items", len(items))
	}
}

func TestWorkspacePreservesBOMAndNewlines(t *testing.T) {
	dir := t.TempDir()
	db, err := OpenStore(filepath.Join(dir, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	media, err := NewMediaServer()
	if err != nil {
		t.Fatal(err)
	}
	defer media.Stop()
	paths := Paths{CanvasDir: filepath.Join(dir, "canvas"), MailDir: filepath.Join(dir, "mail")}
	workspace := NewWorkspace(db, paths, media, nil)
	projectDir := filepath.Join(dir, "notes")
	if err := os.MkdirAll(projectDir, 0o755); err != nil {
		t.Fatal(err)
	}
	project, err := workspace.RegisterProject(projectDir, "Notes")
	if err != nil {
		t.Fatal(err)
	}
	notePath := filepath.Join(projectDir, "note.md")
	original := append([]byte{0xEF, 0xBB, 0xBF}, []byte("# Hello\r\n\r\nBody\r\n")...)
	if err := os.WriteFile(notePath, original, 0o644); err != nil {
		t.Fatal(err)
	}
	doc, err := workspace.Read(notePath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(doc.Text, "\ufeff") || !strings.Contains(doc.Text, "Hello") {
		t.Fatalf("unexpected text: %q", doc.Text)
	}
	if _, err := workspace.Save(notePath, "# Hello\n\nChanged\n", doc.Revision); err != nil {
		t.Fatal(err)
	}
	saved, err := os.ReadFile(notePath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.HasPrefix(saved, []byte{0xEF, 0xBB, 0xBF}) {
		t.Fatal("BOM was not preserved")
	}
	if !bytes.Contains(saved, []byte("\r\n")) || bytes.Contains(saved, []byte("# Hello\n\nChanged")) {
		t.Fatalf("CRLF was not preserved: %q", saved)
	}
	if _, err := workspace.Save(notePath, "changed again", "stale-revision"); err == nil {
		t.Fatal("stale revision should be rejected")
	}
	if _, err := workspace.Save(notePath, "changed again", doc.Revision); err == nil {
		// revision changed after the first save; old revision must be rejected
		t.Fatal("old revision should be rejected after save")
	}
	_ = project
}

func TestMailParseBody(t *testing.T) {
	raw := strings.Join([]string{
		"From: TA <ta@sjtu.edu.cn>",
		"To: student@sjtu.edu.cn",
		"Subject: Hello",
		"MIME-Version: 1.0",
		"Content-Type: multipart/mixed; boundary=outer",
		"",
		"--outer",
		"Content-Type: multipart/alternative; boundary=inner",
		"",
		"--inner",
		"Content-Type: text/plain; charset=utf-8",
		"",
		"plain body",
		"--inner",
		"Content-Type: text/html; charset=utf-8",
		"",
		"<p>html <strong>body</strong></p>",
		"--inner--",
		"--outer",
		"Content-Type: application/pdf; name=report.pdf",
		"Content-Disposition: attachment; filename=report.pdf",
		"Content-Transfer-Encoding: base64",
		"",
		"JVBERi0xLjQK",
		"--outer--",
	}, "\r\n")
	dir := t.TempDir()
	mail := &Mail{paths: Paths{MailDir: dir}}
	text, htmlBody, attachments, snippet := mail.parseBody(mailMessageRow{ID: 7}, strings.NewReader(raw))
	if !strings.Contains(text, "plain body") {
		t.Fatalf("text body: %q", text)
	}
	if !strings.Contains(htmlBody, "html") {
		t.Fatalf("html body: %q", htmlBody)
	}
	if len(attachments) != 1 || attachments[0].Filename != "report.pdf" {
		t.Fatalf("attachments: %#v", attachments)
	}
	if _, err := os.Stat(attachments[0].LocalPath); err != nil {
		t.Fatalf("attachment file: %v", err)
	}
	if snippet == "" {
		t.Fatal("empty snippet")
	}
}

func TestVacuumInto(t *testing.T) {
	dir := t.TempDir()
	db, err := OpenStore(filepath.Join(dir, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	app := &App{db: db}
	target := filepath.Join(dir, "backup.db")
	if err := app.VacuumInto(target); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(target); err != nil || info.Size() == 0 {
		t.Fatalf("vacuum result: %v", err)
	}
}

func TestTodoStateCounts(t *testing.T) {
	dir := t.TempDir()
	db, err := OpenStore(filepath.Join(dir, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	todo := NewTodo(db, nil)
	now := time.Now()
	items := []map[string]any{
		{"title": "today", "dueAt": time.Date(now.Year(), now.Month(), now.Day(), 23, 59, 0, 0, time.Local).Format(time.RFC3339)},
		{"title": "overdue", "dueAt": now.Add(-24 * time.Hour).Format(time.RFC3339)},
		{"title": "done", "done": true},
	}
	for _, item := range items {
		if _, err := todo.Save(item); err != nil {
			t.Fatal(err)
		}
	}
	state, err := todo.State()
	if err != nil {
		t.Fatal(err)
	}
	if state.Today != 1 || state.Overdue != 1 || state.Completed != 1 {
		t.Fatalf("counts: %#v", state)
	}
}

func TestSearchQuery(t *testing.T) {
	dir := t.TempDir()
	db, err := OpenStore(filepath.Join(dir, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`INSERT INTO canvas_courses (id,name,term,code) VALUES (1,'机器学习','2026-2027 Fall','CS3308')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO canvas_sources (id,course_id,name,kind,data) VALUES ('c1:file:1',1,'lecture.pdf','file','{}')`); err != nil {
		t.Fatal(err)
	}
	search := NewSearch(db)
	result, err := search.Query("机器")
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Groups) == 0 {
		t.Fatal("expected search groups")
	}
}

func TestBackupZipCreation(t *testing.T) {
	dir := t.TempDir()
	db, err := OpenStore(filepath.Join(dir, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	app := &App{db: db, paths: Paths{DownloadsDir: dir}}
	if err := app.VacuumInto(filepath.Join(dir, "copy.db")); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "copy.db")); err != nil {
		t.Fatal(err)
	}
}

var _ = context.Background

func TestCanvasEndToEnd(t *testing.T) {
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/courses":
			_, _ = w.Write([]byte(`[{"id":1,"name":"测试课程","course_code":"TEST-01","term":{"name":"2026-2027 Fall"}}]`))
		case "/api/v1/courses/1/folders":
			_, _ = w.Write([]byte(`[{"id":10,"name":"course files","full_name":"course files","parent_folder_id":null},{"id":11,"name":"slides","full_name":"course files/slides","parent_folder_id":10}]`))
		case "/api/v1/courses/1/files":
			_, _ = w.Write([]byte(`[{"id":101,"display_name":"lecture.pdf","filename":"lecture.pdf","content_type":"application/pdf","size":7,"folder_id":11,"url":"/files/101/download"}]`))
		case "/api/v1/courses/1/modules":
			_, _ = w.Write([]byte(`[{"id":20,"name":"Week 1","position":1,"items":[{"id":201,"type":"File","title":"lecture.pdf","content_id":101},{"id":202,"type":"Page","title":"Syllabus","page_url":"syllabus"},{"id":203,"type":"Quiz","title":"Quiz 1","content_id":90}]}]`))
		case "/api/v1/courses/1/quizzes":
			_, _ = w.Write([]byte(`[{"id":90,"title":"Quiz 1","description":"<p>quiz intro</p>","quiz_type":"assignment","question_count":3,"points_possible":10,"due_at":"2026-11-05T15:59:00Z","published":true,"html_url":"https://oc.sjtu.edu.cn/courses/1/quizzes/90"}]`))
		case "/api/v1/courses/1/quizzes/90":
			_, _ = w.Write([]byte(`{"id":90,"title":"Quiz 1","description":"<p>quiz intro</p>","quiz_type":"assignment","question_count":3,"points_possible":10,"due_at":"2026-11-05T15:59:00Z","html_url":"https://oc.sjtu.edu.cn/courses/1/quizzes/90"}`))
		case "/api/v1/courses/1/assignments":
			_, _ = w.Write([]byte(`[{"id":30,"name":"HW1","description":"<p>do it</p>","due_at":"2026-10-30T15:59:00Z","html_url":"https://oc.sjtu.edu.cn/courses/1/assignments/30","points_possible":100,"submission":{"workflow_state":"unsubmitted"}}]`))
		case "/api/v1/courses/1/pages":
			_, _ = w.Write([]byte(`[{"page_id":1,"url":"syllabus","title":"Syllabus","updated_at":"2026-10-01T00:00:00Z"}]`))
		case "/api/v1/courses/1/discussion_topics":
			// 学生视角：不带 only_announcements 只返回讨论，带 true 才返回公告。
			// 讨论接口不返回 is_announcement 字段，客户端必须靠查询参数区分。
			if r.URL.Query().Get("only_announcements") == "true" {
				_, _ = w.Write([]byte(`[{"id":41,"title":"Announcement","message":"<p>hello</p>","posted_at":"2026-10-01T00:00:00Z","html_url":"https://oc.sjtu.edu.cn/courses/1/discussion_topics/41"}]`))
			} else {
				_, _ = w.Write([]byte(`[{"id":40,"title":"Week 1 discussion","message":"<p>talk</p>","posted_at":"2026-10-02T00:00:00Z","html_url":"https://oc.sjtu.edu.cn/courses/1/discussion_topics/40"}]`))
			}
		case "/api/v1/courses/1/pages/syllabus":
			_, _ = w.Write([]byte(`{"page_id":1,"url":"syllabus","title":"Syllabus","body":"<p>page body</p>"}`))
		case "/api/v1/courses/1/discussion_topics/40":
			_, _ = w.Write([]byte(`{"id":40,"title":"Week 1 discussion","message":"<p>talk</p>","html_url":"https://oc.sjtu.edu.cn/courses/1/discussion_topics/40"}`))
		case "/api/v1/courses/1/discussion_topics/41":
			_, _ = w.Write([]byte(`{"id":41,"title":"Announcement","message":"<p>hello announcement</p><p><img src=\"/courses/1/files/101/preview\" alt=\"pic\"></p>","html_url":"https://oc.sjtu.edu.cn/courses/1/discussion_topics/41"}`))
		case "/files/101/download":
			http.Redirect(w, r, server.URL+"/s3/lecture.pdf", http.StatusFound)
		case "/s3/lecture.pdf":
			w.Header().Set("Content-Type", "application/pdf")
			_, _ = w.Write([]byte("%PDF-1.4\nPDFDATA"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	t.Setenv("SJTU_CANVAS_BASE", server.URL+"/api/v1")
	dir := t.TempDir()
	db, err := OpenStore(filepath.Join(dir, "canvas.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	secrets, err := NewSecretStore(filepath.Join(dir, "secrets"))
	if err != nil {
		t.Fatal(err)
	}
	media, err := NewMediaServer()
	if err != nil {
		t.Fatal(err)
	}
	defer media.Stop()
	canvas := NewCanvas(db, Paths{CanvasDir: filepath.Join(dir, "cache")}, secrets, media, nil, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := canvas.Configure(ctx, "token"); err != nil {
		t.Fatal(err)
	}
	state, err := canvas.SyncCourses(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(state.Courses) != 1 || len(state.Items) < 5 {
		t.Fatalf("state: courses=%d items=%d", len(state.Courses), len(state.Items))
	}
	assignment, err := canvas.ReadSource(ctx, "c1:assignment:30")
	if err != nil || !strings.Contains(assignment.Text, "do it") {
		t.Fatalf("assignment read: %v %#v", err, assignment)
	}
	filePath, err := canvas.DownloadSource(ctx, "c1:file:101")
	if err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(filePath); err != nil || string(data) != "%PDF-1.4\nPDFDATA" {
		t.Fatalf("download: %v %q", err, data)
	}
	file, err := canvas.ReadSource(ctx, "c1:file:101")
	if err != nil || file.Format != "pdf" || file.ResourceURL == "" {
		t.Fatalf("file read: %v %#v", err, file)
	}
	// 模块条目必须保留：曾被按文件 ID 去重吞掉，导致「课件」这类只有模块的目录显示为空。
	// 模块里的文件和页面条目都要在，模块下的文件条目还要能直接拿到下载地址。
	var moduleFile, modulePage *CanvasItem
	for index := range state.Items {
		item := state.Items[index]
		if item.ID == "c1:module:20:item:201" {
			moduleFile = &state.Items[index]
		}
		if item.ID == "c1:module:20:item:202" {
			modulePage = &state.Items[index]
		}
	}
	if moduleFile == nil || modulePage == nil {
		t.Fatalf("module items dropped: file=%v page=%v", moduleFile != nil, modulePage != nil)
	}
	if url, _ := moduleFile.Data["url"].(string); url == "" {
		t.Fatalf("module file item missing download url: %#v", moduleFile.Data)
	}
	if modulePage.Kind != "page" {
		t.Fatalf("module page item kind = %q", modulePage.Kind)
	}
	// 测验要作为独立类型入库（此前被当成作业，点击后报“暂不支持”），
	// 顶层条目要能读到正文，模块内的测验项也要能读到。
	var topQuiz, moduleQuiz *CanvasItem
	for index := range state.Items {
		switch state.Items[index].ID {
		case "c1:quiz:90":
			topQuiz = &state.Items[index]
		case "c1:module:20:item:203":
			moduleQuiz = &state.Items[index]
		}
	}
	if topQuiz == nil || topQuiz.Kind != "quiz" {
		t.Fatalf("top-level quiz missing or wrong kind: %#v", topQuiz)
	}
	if moduleQuiz == nil || moduleQuiz.Kind != "quiz" {
		t.Fatalf("module quiz item missing or wrong kind: %#v", moduleQuiz)
	}
	quizDoc, err := canvas.ReadSource(ctx, "c1:quiz:90")
	if err != nil || !strings.Contains(quizDoc.Text, "quiz intro") {
		t.Fatalf("quiz read: %v %#v", err, quizDoc)
	}
	moduleQuizDoc, err := canvas.ReadSource(ctx, "c1:module:20:item:203")
	if err != nil || !strings.Contains(moduleQuizDoc.Text, "quiz intro") {
		t.Fatalf("module quiz read: %v %#v", err, moduleQuizDoc)
	}
	// 公告与讨论是两条不同来源（讨论接口按 only_announcements 区分），都要入库，
	// 且公告要标记为 isAnnouncement ——此前只拉了讨论，学生端的公告整批丢失。
	var discussionItem, announcementItem *CanvasItem
	for index := range state.Items {
		switch state.Items[index].ID {
		case "c1:discussion:40":
			discussionItem = &state.Items[index]
		case "c1:discussion:41":
			announcementItem = &state.Items[index]
		}
	}
	if discussionItem == nil || announcementItem == nil {
		t.Fatalf("discussion/announcement missing: disc=%v ann=%v", discussionItem != nil, announcementItem != nil)
	}
	if v, _ := discussionItem.Data["isAnnouncement"].(bool); v {
		t.Fatalf("discussion wrongly marked as announcement")
	}
	if v, _ := announcementItem.Data["isAnnouncement"].(bool); !v {
		t.Fatalf("announcement not marked: %#v", announcementItem.Data)
	}
	announcementDoc, err := canvas.ReadSource(ctx, "c1:discussion:41")
	if err != nil || !strings.Contains(announcementDoc.Text, "hello announcement") {
		t.Fatalf("announcement read: %v %#v", err, announcementDoc)
	}
	// 正文图片指向 Canvas 鉴权端点，必须改写成本地媒体代理，否则 WebView 加载会 401。
	if strings.Contains(announcementDoc.Text, `src="/courses/1/files/101/preview"`) {
		t.Fatalf("announcement image src not rewritten: %s", announcementDoc.Text)
	}
	if !strings.Contains(announcementDoc.Text, "/r/") {
		t.Fatalf("announcement image not routed via media proxy: %s", announcementDoc.Text)
	}
	if v, _ := announcementDoc.Meta["isAnnouncement"].(bool); !v {
		t.Fatalf("announcement doc meta missing isAnnouncement: %#v", announcementDoc.Meta)
	}
	exportDir := filepath.Join(dir, "export")
	result, err := canvas.ExportCourseFiles(ctx, []int64{1}, exportDir)
	if err != nil {
		t.Fatal(err)
	}
	if result["exported"] != 1 {
		t.Fatalf("export: %#v", result)
	}
}

// Canvas 会话失效时下载会 302 到登录页，登录页是 200 的 HTML；
// 旧逻辑会把它当 PDF 写进缓存，导致之后每次预览都报渲染失败。
func TestCanvasDownloadRejectsLoginPage(t *testing.T) {
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/courses":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`[{"id":1,"name":"测试课程","course_code":"TEST-01"}]`))
		case "/api/v1/courses/1/folders", "/api/v1/courses/1/modules", "/api/v1/courses/1/assignments",
			"/api/v1/courses/1/pages", "/api/v1/courses/1/discussion_topics", "/api/v1/courses/1/quizzes":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`[]`))
		case "/api/v1/courses/1/files":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`[{"id":101,"display_name":"lecture.pdf","filename":"lecture.pdf","content_type":"application/pdf","size":7,"folder_id":0,"url":"/files/101/download"}]`))
		case "/files/101/download":
			http.Redirect(w, r, server.URL+"/login", http.StatusFound)
		case "/login":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(`<!DOCTYPE html><html><body>Please log in</body></html>`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	t.Setenv("SJTU_CANVAS_BASE", server.URL+"/api/v1")
	dir := t.TempDir()
	db, err := OpenStore(filepath.Join(dir, "canvas.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	secrets, err := NewSecretStore(filepath.Join(dir, "secrets"))
	if err != nil {
		t.Fatal(err)
	}
	media, err := NewMediaServer()
	if err != nil {
		t.Fatal(err)
	}
	defer media.Stop()
	canvas := NewCanvas(db, Paths{CanvasDir: filepath.Join(dir, "cache")}, secrets, media, nil, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := canvas.Configure(ctx, "token"); err != nil {
		t.Fatal(err)
	}
	if _, err := canvas.SyncCourses(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := canvas.DownloadSource(ctx, "c1:file:101"); !errors.Is(err, ErrCanvasAuth) {
		t.Fatalf("login redirect must not be cached as file, got %v", err)
	}
	cachePath := canvas.cachePath(1, 101, "lecture.pdf")
	if _, err := os.Stat(cachePath); !os.IsNotExist(err) {
		t.Fatalf("login page was cached as pdf: %v", err)
	}
	// 历史坏缓存（HTML 冒充 PDF）在预览和下载时都要被清掉重下。
	if err := os.WriteFile(cachePath, []byte("<!DOCTYPE html><html>login</html>"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := canvas.ReadSource(ctx, "c1:file:101"); !errors.Is(err, ErrCanvasAuth) {
		t.Fatalf("preview must reject corrupt cache and re-download, got %v", err)
	}
	if _, err := os.Stat(cachePath); !os.IsNotExist(err) {
		t.Fatalf("corrupt cache was not removed: %v", err)
	}
}

// 批量导出到一半会碰到 Canvas 会话过期；无法静默续期时必须明确中止并报登录失效，
// 而不是把后面的文件逐个记成失败。
func TestCanvasExportStopsOnAuthFailure(t *testing.T) {
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/courses":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`[{"id":1,"name":"测试课程","course_code":"TEST-01","term":{"name":"2026-2027 Fall"}}]`))
		case "/api/v1/courses/1/folders", "/api/v1/courses/1/modules", "/api/v1/courses/1/assignments",
			"/api/v1/courses/1/pages", "/api/v1/courses/1/discussion_topics", "/api/v1/courses/1/quizzes":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`[]`))
		case "/api/v1/courses/1/files":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`[{"id":101,"display_name":"a.pdf","filename":"a.pdf","content_type":"application/pdf","size":14,"folder_id":0,"url":"/files/101/download"},{"id":102,"display_name":"b.pdf","filename":"b.pdf","content_type":"application/pdf","size":14,"folder_id":0,"url":"/files/102/download"}]`))
		case "/files/101/download":
			http.Redirect(w, r, server.URL+"/s3/a.pdf", http.StatusFound)
		case "/s3/a.pdf":
			w.Header().Set("Content-Type", "application/pdf")
			_, _ = w.Write([]byte("%PDF-1.4\nPDFDATA"))
		case "/files/102/download":
			http.Redirect(w, r, server.URL+"/login", http.StatusFound)
		case "/login":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(`<!DOCTYPE html><html><body>Please log in</body></html>`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	t.Setenv("SJTU_CANVAS_BASE", server.URL+"/api/v1")
	dir := t.TempDir()
	db, err := OpenStore(filepath.Join(dir, "canvas.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	secrets, err := NewSecretStore(filepath.Join(dir, "secrets"))
	if err != nil {
		t.Fatal(err)
	}
	media, err := NewMediaServer()
	if err != nil {
		t.Fatal(err)
	}
	defer media.Stop()
	canvas := NewCanvas(db, Paths{CanvasDir: filepath.Join(dir, "cache")}, secrets, media, nil, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := canvas.Configure(ctx, "token"); err != nil {
		t.Fatal(err)
	}
	if _, err := canvas.SyncCourses(ctx); err != nil {
		t.Fatal(err)
	}
	result, err := canvas.ExportCourseFiles(ctx, []int64{1}, filepath.Join(dir, "export"))
	if !errors.Is(err, ErrCanvasAuth) {
		t.Fatalf("export must stop with auth error, got result=%v err=%v", result, err)
	}
}

func TestVerifyDownloadedFileRejectsHTML(t *testing.T) {
	dir := t.TempDir()
	cases := []struct {
		name        string
		content     string
		contentType string
		wantErr     bool
	}{
		{"good.pdf", "%PDF-1.4\n...", "application/pdf", false},
		{"login.pdf", "<!DOCTYPE html><html>login</html>", "text/html; charset=utf-8", true},
		{"login2.pdf", "<html><body>login</body></html>", "", true},
		{"broken.pdf", "not a pdf at all", "application/pdf", true},
		{"good.docx", "PK\x03\x04rest", "application/vnd.openxmlformats-officedocument.wordprocessingml.document", false},
		{"bad.docx", "<html>login</html>", "", true},
	}
	for index, tc := range cases {
		path := filepath.Join(dir, strconv.Itoa(index)+"-"+tc.name)
		if err := os.WriteFile(path, []byte(tc.content), 0o644); err != nil {
			t.Fatal(err)
		}
		err := verifyDownloadedFile(path, tc.name, tc.contentType)
		if (err != nil) != tc.wantErr {
			t.Fatalf("%s: err=%v wantErr=%v", tc.name, err, tc.wantErr)
		}
	}
}

func TestTerminalConPTY(t *testing.T) {
	dir := t.TempDir()
	var mu sync.Mutex
	var output strings.Builder
	manager := NewTerminalManager(func(name string, data any) {
		if name != "terminal.data" {
			return
		}
		payload, ok := data.(map[string]any)
		if !ok {
			return
		}
		encoded, _ := payload["data"].(string)
		decoded, err := base64.StdEncoding.DecodeString(encoded)
		if err != nil {
			return
		}
		mu.Lock()
		output.Write(decoded)
		mu.Unlock()
	})
	manager.projectPath = func(string) (string, error) { return dir, nil }
	result, err := manager.Start("test", 80, 24)
	if err != nil {
		t.Fatal(err)
	}
	id, _ := result["id"].(string)
	if id == "" {
		t.Fatal("missing terminal id")
	}
	time.Sleep(700 * time.Millisecond)
	if err := manager.Write(id, "echo TERM_OK\n"); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		text := output.String()
		mu.Unlock()
		if strings.Contains(text, "TERM_OK") {
			manager.Close(id)
			manager.CloseAll()
			return
		}
		time.Sleep(120 * time.Millisecond)
	}
	manager.CloseAll()
	t.Fatal("terminal did not produce expected output")
}

func TestCampusImportRequiresAuthCookies(t *testing.T) {
	secrets, err := NewSecretStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	session := NewCampusSession(secrets, nil, nil)
	if err := session.ImportCookieHeader("route=x; jy-application-resourcemanage=y"); err == nil {
		t.Fatal("video-only cookies must be rejected")
	}
	if session.Connected() {
		t.Fatal("video-only cookies must not report connected")
	}
	if err := session.ImportCookieHeader("JAAuthCookie=abc; JSESSIONID=def; keepalive=ghi"); err != nil {
		t.Fatalf("complete cookie header rejected: %v", err)
	}
	if !session.Connected() {
		t.Fatal("complete cookie header should report connected")
	}
	status := session.Status()
	if status["connected"] != true {
		t.Fatalf("status not connected: %+v", status)
	}
}

func TestShuiyuanTagShapes(t *testing.T) {
	parse := func(raw string) []string {
		t.Helper()
		var page struct {
			TopicList struct {
				Topics []shuiyuanTopicRaw `json:"topics"`
			} `json:"topic_list"`
		}
		if err := json.Unmarshal([]byte(raw), &page); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if len(page.TopicList.Topics) != 1 {
			t.Fatalf("topics: %d", len(page.TopicList.Topics))
		}
		return page.TopicList.Topics[0].Tags
	}
	stringsCase := parse(`{"topic_list":{"topics":[{"id":1,"tags":["选课","实习"]}]}}`)
	if len(stringsCase) != 2 || stringsCase[0] != "选课" {
		t.Fatalf("string tags: %+v", stringsCase)
	}
	objectsCase := parse(`{"topic_list":{"topics":[{"id":1,"tags":[{"id":7,"name":"选课","slug":"7-tag"},{"id":8,"name":"实习"}]}]}}`)
	if len(objectsCase) != 2 || objectsCase[1] != "实习" {
		t.Fatalf("object tags: %+v", objectsCase)
	}
}

func TestFontScaleDefaultAndLegacyCleanup(t *testing.T) {
	dir := t.TempDir()
	db, err := OpenStore(filepath.Join(dir, "settings.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	settings, err := NewSettings(db, nil)
	if err != nil {
		t.Fatal(err)
	}
	if settings.State().FontScale != 100 {
		t.Fatalf("default font scale: %d", settings.State().FontScale)
	}
	if settings.State().FontBasePx < browserDefaultFontPx {
		t.Fatalf("system base should not shrink below the browser default: %f", settings.State().FontBasePx)
	}
	if err := settings.Set("fontScale", 125); err != nil {
		t.Fatal(err)
	}
	if err := settings.Set("fontScale", 20); err == nil {
		t.Fatal("out of range scale should be rejected")
	}
	again, err := NewSettings(db, nil)
	if err != nil {
		t.Fatal(err)
	}
	if again.State().FontScale != 125 {
		t.Fatalf("explicit scale should be preserved: %d", again.State().FontScale)
	}

	legacy := filepath.Join(dir, "legacy.db")
	legacyDB, err := OpenStore(legacy)
	if err != nil {
		t.Fatal(err)
	}
	defer legacyDB.Close()
	if _, err := legacyDB.Exec(`INSERT INTO settings (key, value, updated_at) VALUES ('fontSize', '14', ?)`, Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := NewSettings(legacyDB, nil); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := legacyDB.QueryRow(`SELECT COUNT(*) FROM settings WHERE key = 'fontSize'`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatalf("legacy fontSize preference should be dropped, rows=%d", count)
	}
}

func TestLocalBackupRestore(t *testing.T) {
	root := t.TempDir()
	paths := Paths{
		DataDir:    filepath.Join(root, "data"),
		SecretsDir: filepath.Join(root, "secrets"),
		BackupDir:  filepath.Join(root, "backups"),
	}
	for _, dir := range []string{paths.DataDir, paths.SecretsDir, paths.BackupDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	db, err := OpenStore(filepath.Join(paths.DataDir, "sjtu.db"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO projects (id, name, path, created_at) VALUES ('p1', '课程项目', ?, ?)`,
		filepath.Join(root, "project"), Now()); err != nil {
		t.Fatal(err)
	}
	secrets, err := NewSecretStore(paths.SecretsDir)
	if err != nil {
		t.Fatal(err)
	}
	if err := secrets.SaveRaw("test-token", []byte("secret")); err != nil {
		t.Fatal(err)
	}
	if err := snapshotLocalBackup(db, paths, nil); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()
	if err := os.Remove(filepath.Join(paths.DataDir, "sjtu.db")); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(paths.SecretsDir); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(paths.SecretsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	restored, err := restoreLocalBackup(paths, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !restored {
		t.Fatal("backup was not restored")
	}
	db2, err := OpenStore(filepath.Join(paths.DataDir, "sjtu.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db2.Close()
	var name string
	if err := db2.QueryRow(`SELECT name FROM projects WHERE id = 'p1'`).Scan(&name); err != nil {
		t.Fatal(err)
	}
	if name != "课程项目" {
		t.Fatalf("restored project: %q", name)
	}
	restoredSecrets, err := NewSecretStore(paths.SecretsDir)
	if err != nil {
		t.Fatal(err)
	}
	if data, ok, err := restoredSecrets.LoadRaw("test-token"); err != nil || !ok || string(data) != "secret" {
		t.Fatalf("restored secret: %q %v %v", data, ok, err)
	}
}

func TestNotificationRefreshDoesNotDeadlock(t *testing.T) {
	dir := t.TempDir()
	db, err := OpenStore(filepath.Join(dir, "notify.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	settings, err := NewSettings(db, nil)
	if err != nil {
		t.Fatal(err)
	}
	due := time.Now().Add(time.Hour).Format(time.RFC3339)
	if _, err := db.Exec(`INSERT INTO todo_items
		(id, title, notes, due_at, done, created_at, updated_at)
		VALUES ('todo-test', '复习高等数学', '', ?, 0, ?, ?)`, due, Now(), Now()); err != nil {
		t.Fatal(err)
	}
	notifications := NewNotifications(db, settings, nil, nil, nil)
	done := make(chan struct{})
	go func() {
		notifications.Refresh()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("notification refresh blocked on its own database connection")
	}
	var count int
	if err := db.QueryRow(`SELECT COUNT(*) FROM notifications`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("notifications: %d", count)
	}
}

func TestSchoolCalendarEventMapping(t *testing.T) {
	calendar := &SchoolCalendar{}
	names := map[string]string{"bd8f": "课程"}
	colors := map[string]string{"bd8f": "#5698DB"}
	event, ok := calendar.mapEvent(rawSchoolEvent{
		EventID: "e1", Title: "高等数学I", StartTime: "2026-10-29 08:00",
		EndTime: "2026-10-29 09:40", Location: stringPointer("上院211"),
		CalendarID: "bd8f", Recurrence: 1,
	}, names, colors)
	if !ok {
		t.Fatal("event should be mapped")
	}
	if event.StartAt != "2026-10-29T00:00:00Z" || event.EndAt != "2026-10-29T01:40:00Z" {
		t.Fatalf("unexpected UTC times: %s %s", event.StartAt, event.EndAt)
	}
	if event.CalendarName != "课程" || event.Color == nil || *event.Color != "#5698DB" {
		t.Fatalf("calendar metadata: %+v", event)
	}
	if event.Location == nil || *event.Location != "上院211" {
		t.Fatalf("location: %+v", event.Location)
	}
	allDay, ok := calendar.mapEvent(rawSchoolEvent{
		EventID: "e2", Title: "校庆", StartTime: "2026-10-29", EndTime: "2026-10-29", AllDay: true,
	}, map[string]string{"schoolCalendar": "校历"}, map[string]string{})
	if !ok || !allDay.AllDay || allDay.CalendarName != "校历" {
		t.Fatalf("fallback event: %+v", allDay)
	}
}

func TestCompareVersions(t *testing.T) {
	cases := []struct {
		left, right string
		want        int
	}{
		{"1.1.0", "1.0.0", 1},
		{"v1.1.0", "1.1.0", 0},
		{"1.1", "1.1.0", 0},
		{"1.1.0+build.9", "1.1.0+build.1", 0},
		{"1.10.0", "1.9.9", 1},
	}
	for _, item := range cases {
		if got := compareVersions(item.left, item.right); got != item.want {
			t.Fatalf("compareVersions(%q, %q) = %d, want %d", item.left, item.right, got, item.want)
		}
		if got := compareVersions(item.right, item.left); got != -item.want {
			t.Fatalf("reverse compareVersions(%q, %q) = %d, want %d", item.right, item.left, got, -item.want)
		}
	}
}

func TestCallWaitsForStartup(t *testing.T) {
	instance := NewApp()
	instance.router = NewRouter()
	instance.router.Handle("ping", func([]json.RawMessage) (any, error) {
		return "pong", nil
	})

	done := make(chan string, 1)
	failure := make(chan error, 1)
	go func() {
		value, err := instance.Call("ping", "[]")
		if err != nil {
			failure <- err
			return
		}
		done <- value
	}()

	select {
	case value := <-done:
		t.Fatalf("Call returned before startup finished: %s", value)
	case err := <-failure:
		t.Fatalf("Call failed before startup finished: %v", err)
	case <-time.After(100 * time.Millisecond):
	}

	close(instance.ready)

	select {
	case value := <-done:
		if value != `"pong"` {
			t.Fatalf("unexpected result: %s", value)
		}
	case err := <-failure:
		t.Fatalf("call: %v", err)
	case <-time.After(2 * time.Second):
		t.Fatal("Call did not resume after startup")
	}
}

func TestCallReportsStartupError(t *testing.T) {
	instance := NewApp()
	instance.startErr = errors.New("boom")
	close(instance.ready)
	if _, err := instance.Call("ping", "[]"); err == nil || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("expected startup error, got %v", err)
	}
}
