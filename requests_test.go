package main

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRequestsBacklog(t *testing.T) {
	auth, _ := testUploadAuth(t)
	cookie := loginTestUploader(t, auth)
	session, err := auth.session(sessionTestRequest(cookie, ""))
	if err != nil || session == nil {
		t.Fatal(err)
	}
	directory := t.TempDir()
	if err := os.WriteFile(filepath.Join(directory, "Sparta.mp3"), []byte("audio"), 0600); err != nil {
		t.Fatal(err)
	}
	h := &requestsHandler{auth: auth, directory: directory}
	post := func(values url.Values, signed bool) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest("POST", "/requests", strings.NewReader(values.Encode()))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		if signed {
			r.AddCookie(cookie)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	form := url.Values{"action": {"create"}, "csrf": {session.CSRF}, "title": {"<script>alert(1)</script>"}, "source": {"https://example.com/clip?t=12"}, "notes": {"At 0:12"}}
	if w := post(form, false); w.Code != 401 {
		t.Fatal(w.Code)
	}
	form.Set("csrf", "bad")
	if w := post(form, true); w.Code != 403 {
		t.Fatal(w.Code)
	}
	form.Set("csrf", session.CSRF)
	form.Set("source", "javascript:alert(1)")
	if w := post(form, true); w.Code != 400 {
		t.Fatal(w.Code)
	}
	form.Set("source", "https://example.com/clip?t=12")
	// Requests are available to signed-in users outside the upload allowlist.
	auth.allowedIDs = "someone-else"
	if w := post(form, true); w.Code != 303 {
		t.Fatal(w.Code, w.Body.String())
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", "/requests", nil))
	if w.Code != http.StatusOK || w.Header().Get("Location") != "" || !strings.Contains(w.Body.String(), "Sign in to access sound requests") || !strings.Contains(w.Body.String(), `/auth/discord?next=/requests`) || strings.Contains(w.Body.String(), "At 0:12") {
		t.Fatal("anonymous backlog access", w.Code, w.Body.String())
	}
	signedRequest := httptest.NewRequest("GET", "/requests", nil)
	signedRequest.AddCookie(cookie)
	w = httptest.NewRecorder()
	h.ServeHTTP(w, signedRequest)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "At 0:12") || !strings.Contains(w.Body.String(), "&lt;script&gt;") || strings.Contains(w.Body.String(), "<script>alert(1)</script>") {
		t.Fatal(w.Code, w.Body.String())
	}
	status := url.Values{"action": {"status"}, "csrf": {session.CSRF}, "id": {"1"}, "status": {"Added"}}
	if w := post(status, true); w.Code != 403 {
		t.Fatal(w.Code)
	}
	if _, err := auth.db.Exec("UPDATE upload_sessions SET user_id=?", adminDiscordID); err != nil {
		t.Fatal(err)
	}
	status.Set("status", "bogus")
	if w := post(status, true); w.Code != 400 {
		t.Fatal(w.Code)
	}
	status.Set("status", "Added")
	for _, sound := range []string{"", "missing.mp3", "../Sparta.mp3"} {
		status.Set("sound", sound)
		if w := post(status, true); w.Code != 400 {
			t.Fatal(w.Code, w.Body.String())
		}
	}
	var unchanged string
	auth.db.QueryRow("SELECT status FROM sound_requests WHERE id=1").Scan(&unchanged)
	if unchanged != "Requested" {
		t.Fatal("invalid sound changed status", unchanged)
	}
	status.Set("sound", "Sparta.mp3")
	if w := post(status, true); w.Code != 303 {
		t.Fatal(w.Code, w.Body.String())
	}
	var userID, username string
	if err := auth.db.QueryRow("SELECT user_id,username FROM sound_requests WHERE id=1").Scan(&userID, &username); err != nil || userID != session.ID || username != session.Username {
		t.Fatal("request attribution", userID, username, err)
	}
	var stored string
	if err := auth.db.QueryRow("SELECT status FROM sound_requests WHERE id=1").Scan(&stored); err != nil || stored != "Added" {
		t.Fatal(stored, err)
	}
	r := httptest.NewRequest("GET", "/requests?view=archive", nil)
	r.AddCookie(cookie)
	w = httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if !strings.Contains(w.Body.String(), "Update status") || !strings.Contains(w.Body.String(), "Fulfilled by:") || !strings.Contains(w.Body.String(), "/library-audio?file=Sparta.mp3") {
		t.Fatal("owner missing status controls")
	}
}

func TestRequestsLoginReturn(t *testing.T) {
	auth, _ := testUploadAuth(t)
	w := httptest.NewRecorder()
	auth.login(w, httptest.NewRequest(http.MethodGet, "/auth/discord?next=/requests", nil))
	found := false
	for _, cookie := range w.Result().Cookies() {
		if cookie.Name == "soundboard_upload_oauth_return" && cookie.Value == "/requests" {
			found = true
		}
	}
	if !found {
		t.Fatal("missing requests login return")
	}
}

func TestRequestArchiveAndDeletion(t *testing.T) {
	auth, _ := testUploadAuth(t)
	cookie := loginTestUploader(t, auth)
	session, _ := auth.session(sessionTestRequest(cookie, ""))
	directory := t.TempDir()
	if err := os.WriteFile(filepath.Join(directory, "Sparta.mp3"), []byte("audio"), 0600); err != nil {
		t.Fatal(err)
	}
	h := &requestsHandler{auth: auth, directory: directory}
	post := func(action, csrf string) *httptest.ResponseRecorder {
		form := url.Values{"action": {action}, "csrf": {csrf}, "id": {"1"}}
		r := httptest.NewRequest("POST", "/requests", strings.NewReader(form.Encode()))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		r.AddCookie(cookie)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	if _, err := auth.db.Exec(`INSERT INTO sound_requests(id,title,user_id,username,created_at) VALUES(1,'Archive me','12345','requester','2026-11-02T15:30:36Z')`); err != nil {
		t.Fatal(err)
	}
	for _, action := range []string{"archive", "restore", "delete", "confirm-delete"} {
		if w := post(action, session.CSRF); w.Code != 403 {
			t.Fatal(action, w.Code)
		}
	}
	auth.db.Exec("UPDATE upload_sessions SET user_id=?", adminDiscordID)
	for _, action := range []string{"archive", "restore", "delete", "confirm-delete"} {
		if w := post(action, "invalid"); w.Code != 403 {
			t.Fatal(action, w.Code)
		}
	}
	if w := post("archive", session.CSRF); w.Code != 303 {
		t.Fatal(w.Code, w.Body.String())
	}
	get := func(path string) string {
		r := httptest.NewRequest("GET", path, nil)
		r.AddCookie(cookie)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != 200 {
			t.Fatal(w.Code, w.Body.String())
		}
		return w.Body.String()
	}
	if strings.Contains(get("/requests"), "Archive me") || !strings.Contains(get("/requests?view=archive"), "Archive me") {
		t.Fatal("archive visibility")
	}
	if w := post("restore", session.CSRF); w.Code != 303 {
		t.Fatal(w.Code)
	}
	if !strings.Contains(get("/requests"), "Archive me") {
		t.Fatal("restore missing")
	}
	// Fill the archive, then verify capacity rejects a new archive without deleting anything.
	for i := 2; i <= 101; i++ {
		if _, err := auth.db.Exec(`INSERT INTO sound_requests(id,title,user_id,username,created_at) VALUES(?,'Old request','12345','requester','2026-11-02T15:30:36Z')`, i); err != nil {
			t.Fatal(err)
		}
		if _, err := auth.db.Exec("INSERT INTO archived_sound_requests(request_id) VALUES(?)", i); err != nil {
			t.Fatal(err)
		}
	}
	if w := post("archive", session.CSRF); w.Code != 409 {
		t.Fatal(w.Code)
	}
	var count int
	if w := post("delete", session.CSRF); w.Code != 200 || !strings.Contains(w.Body.String(), "Permanently delete request") {
		t.Fatal(w.Code, w.Body.String())
	}
	auth.db.QueryRow("SELECT COUNT(*) FROM sound_requests WHERE id=1").Scan(&count)
	if count != 1 {
		t.Fatal("confirmation deleted request")
	}
	if w := post("confirm-delete", session.CSRF); w.Code != 303 {
		t.Fatal(w.Code)
	}
	auth.db.QueryRow("SELECT COUNT(*) FROM sound_requests WHERE id=1").Scan(&count)
	if count != 0 {
		t.Fatal("request not deleted")
	}
	// Archived deletion cascades to the archive entry.
	if _, err := auth.db.Exec("DELETE FROM sound_requests WHERE id=2"); err != nil {
		t.Fatal(err)
	}
	auth.db.QueryRow("SELECT COUNT(*) FROM archived_sound_requests").Scan(&count)
	if count != 99 {
		t.Fatal("archive entry not deleted", count)
	}
}

func TestRequestStatusArchiveTransitions(t *testing.T) {
	auth, _ := testUploadAuth(t)
	directory := t.TempDir()
	if err := os.WriteFile(filepath.Join(directory, "Sparta.mp3"), []byte("audio"), 0600); err != nil {
		t.Fatal(err)
	}
	h := &requestsHandler{auth: auth, directory: directory}
	if _, err := auth.db.Exec(`INSERT INTO sound_requests(id,title,user_id,username,created_at) VALUES(1,'Transition','12345','requester','2026-11-02T15:30:36Z')`); err != nil {
		t.Fatal(err)
	}
	for _, status := range []string{"Added", "Declined", "Requested", "In progress", "Added", "In progress"} {
		if code, err := h.changeStatus(1, status, "Sparta.mp3"); code != 0 {
			t.Fatal(code, err)
		}
		var stored string
		var linked string
		auth.db.QueryRow("SELECT COALESCE((SELECT filename FROM request_sounds WHERE request_id=1),'')").Scan(&linked)
		if (status == "Added" && linked != "Sparta.mp3") || (status != "Added" && linked != "") {
			t.Fatal("incorrect fulfillment", status, linked)
		}
		var archived int
		auth.db.QueryRow("SELECT status FROM sound_requests WHERE id=1").Scan(&stored)
		auth.db.QueryRow("SELECT COUNT(*) FROM archived_sound_requests WHERE request_id=1").Scan(&archived)
		want := 0
		if status == "Added" || status == "Declined" {
			want = 1
		}
		if stored != status || archived != want {
			t.Fatal(status, stored, archived)
		}
	}
	for i := 2; i <= 101; i++ {
		if _, err := auth.db.Exec(`INSERT INTO sound_requests(id,title,user_id,username,created_at) VALUES(?,'Old','12345','requester','2026-11-02T15:30:36Z')`, i); err != nil {
			t.Fatal(err)
		}
		if _, err := auth.db.Exec("INSERT INTO archived_sound_requests(request_id) VALUES(?)", i); err != nil {
			t.Fatal(err)
		}
	}
	if code, _ := h.changeStatus(1, "Added", "Sparta.mp3"); code != 409 {
		t.Fatal(code)
	}
	var status string
	auth.db.QueryRow("SELECT status FROM sound_requests WHERE id=1").Scan(&status)
	if status != "In progress" {
		t.Fatal("partial status change", status)
	}
	// Changing outcomes within a full archive must still succeed.
	if code, err := h.changeStatus(2, "Declined", ""); code != 0 {
		t.Fatal(code, err)
	}
	if code, err := h.changeStatus(2, "Requested", ""); code != 0 {
		t.Fatal(code, err)
	}
	if code, err := h.changeStatus(1, "Added", "Sparta.mp3"); code != 0 {
		t.Fatal(code, err)
	}
	// Upgrade existing completed requests without touching active or manually archived entries.
	auth.db.Exec("DELETE FROM archived_sound_requests WHERE request_id=1")
	auth.db.Exec("PRAGMA user_version=5")
	if err := initializeDatabase(auth.db, "", ""); err != nil {
		t.Fatal(err)
	}
	var count int
	auth.db.QueryRow("SELECT COUNT(*) FROM archived_sound_requests WHERE request_id=1").Scan(&count)
	if count != 1 {
		t.Fatal("completed request not migrated")
	}
}

func TestRequestSoundFollowsRenameAndSurvivesRemoval(t *testing.T) {
	h, cookie, csrf, _ := testAdmin(t)
	writeAdminSound(t, h, "Original.mp3")
	if _, err := h.auth.db.Exec(`INSERT INTO sound_requests(id,title,user_id,username,created_at,status) VALUES(1,'Request','123','requester','2026-11-02T15:30:36Z','Added')`); err != nil {
		t.Fatal(err)
	}
	if _, err := h.auth.db.Exec("INSERT INTO request_sounds VALUES(1,'Original.mp3')"); err != nil {
		t.Fatal(err)
	}
	if w := adminRequest(h, cookie, csrf, "rename", "Original", "Renamed"); w.Code != 303 {
		t.Fatal(w.Code, w.Body.String())
	}
	var filename string
	if err := h.auth.db.QueryRow("SELECT filename FROM request_sounds WHERE request_id=1").Scan(&filename); err != nil || filename != "Renamed.mp3" {
		t.Fatal(filename, err)
	}
	if w := adminRequest(h, cookie, csrf, "delete", "Renamed", ""); w.Code != 303 {
		t.Fatal(w.Code, w.Body.String())
	}
	r := httptest.NewRequest("GET", "/requests", nil)
	r.AddCookie(cookie)
	w := httptest.NewRecorder()
	(&requestsHandler{auth: h.auth, directory: h.directory}).ServeHTTP(w, r)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "Renamed.mp3") || !strings.Contains(w.Body.String(), "no longer in library") {
		t.Fatal(w.Code, w.Body.String())
	}
	if _, err := h.auth.db.Exec("DELETE FROM sound_requests WHERE id=1"); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := h.auth.db.QueryRow("SELECT COUNT(*) FROM request_sounds").Scan(&count); err != nil || count != 0 {
		t.Fatal("orphaned request sound", count, err)
	}
}

func TestSoundChangeRequestsRequireReview(t *testing.T) {
	auth, _ := testUploadAuth(t)
	cookie := loginTestUploader(t, auth)
	session, err := auth.session(sessionTestRequest(cookie, ""))
	if err != nil || session == nil {
		t.Fatal(err)
	}
	auth.allowedIDs = "someone-else"
	directory := t.TempDir()
	filename := filepath.Join(directory, "Original.mp3")
	if err := os.WriteFile(filename, []byte("original audio"), 0600); err != nil {
		t.Fatal(err)
	}
	h := &requestsHandler{auth: auth, directory: directory}
	post := func(kind, sound, newName, csrf string, signed bool) *httptest.ResponseRecorder {
		values := url.Values{"action": {"create-change"}, "csrf": {csrf}, "change_type": {kind}, "sound": {sound}, "new_name": {newName}, "notes": {"Please fix this <name>"}}
		r := httptest.NewRequest("POST", "/requests", strings.NewReader(values.Encode()))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		if signed {
			r.AddCookie(cookie)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	if w := post("rename", "Original", "Better name", session.CSRF, false); w.Code != 401 {
		t.Fatal(w.Code)
	}
	if w := post("rename", "Original", "Better name", "bad", true); w.Code != 403 {
		t.Fatal(w.Code)
	}
	for _, tc := range [][3]string{{"bogus", "Original", "Better"}, {"rename", "Missing", "Better"}, {"rename", "../Original", "Better"}, {"rename", "Original", "Original"}, {"rename", "Original", "../escape"}, {"rename", "Original", "x"}} {
		if w := post(tc[0], tc[1], tc[2], session.CSRF, true); w.Code != 400 {
			t.Fatal(tc, w.Code, w.Body.String())
		}
	}
	for _, kind := range []string{"rename", "delete"} {
		if w := post(kind, "Original", "Better name", session.CSRF, true); w.Code != 303 {
			t.Fatal(kind, w.Code, w.Body.String())
		}
	}
	if data, err := os.ReadFile(filename); err != nil || string(data) != "original audio" {
		t.Fatal("request changed the sound", err)
	}
	if _, err := os.Stat(filepath.Join(directory, "Better name.mp3")); !os.IsNotExist(err) {
		t.Fatal("rename request performed a rename")
	}
	var kind, target, newName, username string
	if err := auth.db.QueryRow("SELECT c.kind,c.sound_name,c.new_name,r.username FROM sound_change_requests c JOIN sound_requests r ON r.id=c.request_id WHERE c.request_id=1").Scan(&kind, &target, &newName, &username); err != nil || kind != "rename" || target != "Original" || newName != "Better name" || username != session.Username {
		t.Fatal(kind, target, newName, username, err)
	}
	get := func(path string) string {
		r := httptest.NewRequest("GET", path, nil)
		r.AddCookie(cookie)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != 200 {
			t.Fatal(w.Code, w.Body.String())
		}
		return w.Body.String()
	}
	body := get("/requests?change=rename&sound=Original")
	if !strings.Contains(body, "Better name") || !strings.Contains(body, "Please fix this &lt;name&gt;") || strings.Contains(body, "Review in Manage sounds") {
		t.Fatal(body)
	}
	values := url.Values{"action": {"status"}, "csrf": {session.CSRF}, "id": {"1"}, "status": {"Added"}}
	r := httptest.NewRequest("POST", "/requests", strings.NewReader(values.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.AddCookie(cookie)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != 403 {
		t.Fatal("requester can complete change", w.Code)
	}
	if _, err := auth.db.Exec("UPDATE upload_sessions SET user_id=?", adminDiscordID); err != nil {
		t.Fatal(err)
	}
	body = get("/requests")
	if !strings.Contains(body, "Review in Manage sounds") || !strings.Contains(body, ">Completed</option>") {
		t.Fatal(body)
	}
	for _, id := range []int64{1, 2} {
		if code, err := h.changeStatus(id, "Added", ""); code != 0 {
			t.Fatal(code, err)
		}
	}
	body = get("/requests?view=archive")
	if !strings.Contains(body, ">Completed</span>") {
		t.Fatal("change outcome not shown as Completed", body)
	}
	if err := os.Remove(filename); err != nil {
		t.Fatal(err)
	}
	if code, err := h.changeStatus(2, "Requested", ""); code != 0 {
		t.Fatal(code, err)
	}
	if code, err := h.changeStatus(2, "Added", ""); code != 0 {
		t.Fatal("deleted sound cannot be marked completed", code, err)
	}
	if _, err := auth.db.Exec("DELETE FROM sound_requests WHERE id=1"); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := auth.db.QueryRow("SELECT COUNT(*) FROM sound_change_requests WHERE request_id=1").Scan(&count); err != nil || count != 0 {
		t.Fatal("orphaned change details", count, err)
	}
}

func testChangeApproval(t *testing.T, kind, newName string) (*requestsHandler, *http.Cookie, string, *int) {
	t.Helper()
	admin, cookie, csrf, published := testAdmin(t)
	writeAdminSound(t, admin, "Original.mp3")
	session, err := admin.auth.session(sessionTestRequest(cookie, ""))
	if err != nil {
		t.Fatal(err)
	}
	h := &requestsHandler{auth: admin.auth, directory: admin.directory, admin: admin}
	if err := h.createChange(kind, "Original", newName, "Please review", session); err != nil {
		t.Fatal(err)
	}
	return h, cookie, csrf, published
}
func postChangeApproval(h *requestsHandler, cookie *http.Cookie, csrf, action string) *httptest.ResponseRecorder {
	values := url.Values{"csrf": {csrf}, "action": {action}, "id": {"1"}, "new_name": {"Ignore this forged name"}}
	r := httptest.NewRequest("POST", "/requests", strings.NewReader(values.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if cookie != nil {
		r.AddCookie(cookie)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}
func TestApproveRenameAppliesAndArchives(t *testing.T) {
	h, cookie, csrf, published := testChangeApproval(t, "rename", "Approved name")
	if w := postChangeApproval(h, nil, csrf, "approve"); w.Code != 401 {
		t.Fatal(w.Code)
	}
	if w := postChangeApproval(h, cookie, "bad", "approve"); w.Code != 403 {
		t.Fatal(w.Code)
	}
	if _, err := h.auth.db.Exec("UPDATE upload_sessions SET user_id='12345'"); err != nil {
		t.Fatal(err)
	}
	if w := postChangeApproval(h, cookie, csrf, "approve"); w.Code != 403 {
		t.Fatal(w.Code)
	}
	h.auth.db.Exec("UPDATE upload_sessions SET user_id=?", adminDiscordID)
	if err := h.admin.metadata.saveBoardVolume("Original", .35); err != nil {
		t.Fatal(err)
	}
	if w := postChangeApproval(h, cookie, csrf, "approve"); w.Code != 303 {
		t.Fatal(w.Code, w.Body.String())
	}
	if _, ok := librarySoundName(h.directory, "Approved name.mp3"); !ok {
		t.Fatal("requested name was not applied")
	}
	if _, err := os.Stat(filepath.Join(h.directory, "Original.mp3")); !os.IsNotExist(err) {
		t.Fatal("original name retained")
	}
	if h.admin.metadata.BoardVolume("Approved name") != .35 {
		t.Fatal("rename lost volume")
	}
	var status string
	var archived int
	h.auth.db.QueryRow("SELECT status FROM sound_requests WHERE id=1").Scan(&status)
	h.auth.db.QueryRow("SELECT COUNT(*) FROM archived_sound_requests WHERE request_id=1").Scan(&archived)
	if status != "Added" || archived != 1 || *published != 1 {
		t.Fatal(status, archived, *published)
	}
	if w := postChangeApproval(h, cookie, csrf, "approve"); w.Code != 409 {
		t.Fatal("completed request applied twice", w.Code)
	}
}
func TestApproveDeletionRequiresConfirmation(t *testing.T) {
	h, cookie, csrf, published := testChangeApproval(t, "delete", "")
	if w := postChangeApproval(h, cookie, csrf, "approve"); w.Code != 200 || !strings.Contains(w.Body.String(), "Approve deletion of") {
		t.Fatal(w.Code, w.Body.String())
	}
	if _, ok := librarySoundName(h.directory, "Original.mp3"); !ok || *published != 0 {
		t.Fatal("confirmation screen deleted sound")
	}
	if w := postChangeApproval(h, cookie, csrf, "confirm-approve"); w.Code != 303 {
		t.Fatal(w.Code, w.Body.String())
	}
	if _, err := os.Stat(filepath.Join(h.directory, "Original.mp3")); !os.IsNotExist(err) {
		t.Fatal("approved deletion not applied")
	}
	archived, err := filepath.Glob(filepath.Join(h.directory, ".admin-archive-*", "Original.mp3"))
	if err != nil || len(archived) != 1 {
		t.Fatal("audio not preserved for recovery", archived, err)
	}
	var status string
	h.auth.db.QueryRow("SELECT status FROM sound_requests WHERE id=1").Scan(&status)
	if status != "Added" || *published != 1 {
		t.Fatal(status, *published)
	}
}
func TestRequestApprovalFailuresLeaveSoundAndRequest(t *testing.T) {
	for _, failure := range []string{"conflict", "full archive", "database failure"} {
		t.Run(failure, func(t *testing.T) {
			h, cookie, csrf, published := testChangeApproval(t, "rename", "Approved name")
			expected := 409
			switch failure {
			case "conflict":
				writeAdminSound(t, h.admin, "Approved name.mp3")
			case "full archive":
				for i := 2; i <= 101; i++ {
					if _, err := h.auth.db.Exec("INSERT INTO sound_requests(id,title,user_id,username,created_at) VALUES(?,'Old','123','user','2026-11-02T15:30:36Z')", i); err != nil {
						t.Fatal(err)
					}
					if _, err := h.auth.db.Exec("INSERT INTO archived_sound_requests(request_id) VALUES(?)", i); err != nil {
						t.Fatal(err)
					}
				}
			case "database failure":
				expected = 500
				if _, err := h.auth.db.Exec("CREATE TRIGGER fail_approval BEFORE INSERT ON archived_sound_requests BEGIN SELECT RAISE(FAIL,'test failure'); END"); err != nil {
					t.Fatal(err)
				}
			}
			if w := postChangeApproval(h, cookie, csrf, "approve"); w.Code != expected {
				t.Fatal(w.Code, w.Body.String())
			}
			if _, ok := librarySoundName(h.directory, "Original.mp3"); !ok {
				t.Fatal("failed approval removed original")
			}
			if failure != "conflict" {
				if _, err := os.Stat(filepath.Join(h.directory, "Approved name.mp3")); !os.IsNotExist(err) {
					t.Fatal("failed approval left renamed audio")
				}
			}
			var status string
			var archived int
			h.auth.db.QueryRow("SELECT status FROM sound_requests WHERE id=1").Scan(&status)
			h.auth.db.QueryRow("SELECT COUNT(*) FROM archived_sound_requests WHERE request_id=1").Scan(&archived)
			if status != "Requested" || archived != 0 || *published != 0 {
				t.Fatal("partial approval", status, archived, *published)
			}
		})
	}
}
