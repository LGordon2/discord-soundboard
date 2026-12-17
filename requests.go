package main

import (
	"crypto/subtle"
	"database/sql"
	"fmt"
	"html/template"
	"log"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

var requestsTemplate = template.Must(template.New("requests.html").Funcs(template.FuncMap{
	"requestDate": func(value string) string {
		parsed, err := time.Parse(time.RFC3339, value)
		if err != nil {
			return value
		}
		return parsed.Format("Jan 2, 2006")
	},
}).ParseFS(adminAssets, "admin.html", "requests.html"))

type soundRequest struct {
	ID                                              int64
	Title, Source, Notes, Username, Created, Status string
	Sound                                           string
	SoundAvailable                                  bool
	Kind, Target, NewName, StatusLabel              string
}
type requestsPage struct {
	SignedIn, Admin, Archived bool
	Applied                   bool
	DeleteID                  int64
	DeleteTitle               string
	ApproveID                 int64
	ApproveSound              string
	CSRF, Username            string
	Requests                  []soundRequest
	Sounds                    []string
	LibraryNames              []string
	SelectedSound, ChangeType string
}
type requestsHandler struct {
	auth      *uploadAuth
	directory string
	admin     *adminHandler
}

func (h *requestsHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if r.URL.Path != "/requests" {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodPost {
		w.Header().Set("Allow", "GET, POST")
		w.WriteHeader(405)
		return
	}
	session, err := h.auth.session(r)
	if err != nil {
		http.Error(w, "Could not load Discord login", 503)
		return
	}
	page := requestsPage{Archived: r.URL.Query().Get("view") == "archive", SelectedSound: r.URL.Query().Get("sound"), ChangeType: r.URL.Query().Get("change"), Applied: r.URL.Query().Get("done") == "applied"}
	if session != nil && h.auth.configured() {
		page.SignedIn = true
		page.Admin = session.ID == adminDiscordID
		page.CSRF = session.CSRF
		page.Username = session.Username
	}
	if !page.SignedIn && r.Method == http.MethodGet {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		if err := requestsTemplate.ExecuteTemplate(w, "requests.html", page); err != nil {
			log.Printf("[requests] render: %v", err)
		}
		return
	}
	if r.Method == http.MethodPost {
		if !page.SignedIn {
			http.Error(w, "Sign in with Discord to request a sound", 401)
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, 8192)
		if err := r.ParseForm(); err != nil {
			http.Error(w, "Invalid request", 400)
			return
		}
		if csrf := r.PostForm.Get("csrf"); csrf == "" || subtle.ConstantTimeCompare([]byte(csrf), []byte(session.CSRF)) != 1 {
			http.Error(w, "Invalid request. Reload the page and try again.", 403)
			return
		}
		switch r.PostForm.Get("action") {
		case "approve", "confirm-approve":
			if !page.Admin {
				http.Error(w, "Administrator access required", 403)
				return
			}
			id, e := strconv.ParseInt(r.PostForm.Get("id"), 10, 64)
			if e != nil || id <= 0 {
				http.Error(w, "Invalid request", 400)
				return
			}
			var kind, target, newName, status string
			var archived bool
			err = h.auth.db.QueryRow("SELECT c.kind,c.sound_name,c.new_name,r.status,EXISTS(SELECT 1 FROM archived_sound_requests WHERE request_id=r.id) FROM sound_change_requests c JOIN sound_requests r ON r.id=c.request_id WHERE r.id=?", id).Scan(&kind, &target, &newName, &status, &archived)
			if err == sql.ErrNoRows {
				http.NotFound(w, r)
				return
			}
			if err != nil {
				http.Error(w, "Could not load request", 500)
				return
			}
			if archived || (status != "Requested" && status != "In progress") {
				http.Error(w, "This request was already completed or archived. Reload the backlog.", 409)
				return
			}
			if kind == "delete" && r.PostForm.Get("action") == "approve" {
				page.ApproveID = id
				page.ApproveSound = target
				w.Header().Set("Content-Type", "text/html; charset=utf-8")
				if err := requestsTemplate.ExecuteTemplate(w, "requests.html", page); err != nil {
					log.Printf("[requests] render approval: %v", err)
				}
				return
			}
			if h.admin == nil {
				http.Error(w, "Request approval is unavailable", 503)
				return
			}
			code, message := h.admin.changeForRequest(target, newName, kind, id)
			if code != 0 {
				http.Error(w, message, code)
				return
			}
			http.Redirect(w, r, "/requests?done=applied", http.StatusSeeOther)
			return
		case "create-change":
			kind, name, newName, notes := r.PostForm.Get("change_type"), r.PostForm.Get("sound"), strings.TrimSpace(r.PostForm.Get("new_name")), strings.TrimSpace(r.PostForm.Get("notes"))
			_, mp3 := librarySoundName(h.directory, name+".mp3")
			_, ogg := librarySoundName(h.directory, name+".ogg")
			if (kind != "rename" && kind != "delete") || (!mp3 && !ogg) || utf8.RuneCountInString(notes) > 1000 {
				http.Error(w, "Choose an existing sound and a rename or deletion request, with notes up to 1000 characters", 400)
				return
			}
			if kind == "rename" && (!validUploadName(newName) || newName == name) {
				http.Error(w, "Choose a different sound name of 2–32 characters without slashes or control characters", 400)
				return
			}
			if kind == "delete" {
				newName = ""
			}
			err = h.createChange(kind, name, newName, notes, session)
		case "create":
			title, source, notes := strings.TrimSpace(r.PostForm.Get("title")), strings.TrimSpace(r.PostForm.Get("source")), strings.TrimSpace(r.PostForm.Get("notes"))
			if utf8.RuneCountInString(title) < 2 || utf8.RuneCountInString(title) > 120 || len(source) > 2048 || utf8.RuneCountInString(notes) > 1000 {
				http.Error(w, "Use a title of 2–120 characters, a link up to 2048 bytes, and notes up to 1000 characters.", 400)
				return
			}
			if source != "" {
				u, e := url.Parse(source)
				if e != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") || u.User != nil {
					http.Error(w, "Use an http or https source link", 400)
					return
				}
			}
			_, err = h.auth.db.Exec(`INSERT INTO sound_requests(title,source,notes,user_id,username,created_at,status) VALUES(?,?,?,?,?,?,'Requested')`, title, source, notes, session.ID, session.Username, time.Now().UTC().Format(time.RFC3339))
		case "archive", "restore", "delete", "confirm-delete":
			if !page.Admin {
				http.Error(w, "Administrator access required", 403)
				return
			}
			id, e := strconv.ParseInt(r.PostForm.Get("id"), 10, 64)
			if e != nil || id <= 0 {
				http.Error(w, "Invalid request", 400)
				return
			}
			action := r.PostForm.Get("action")
			if action == "delete" {
				page.DeleteID = id
				err = h.auth.db.QueryRow("SELECT title FROM sound_requests WHERE id=?", id).Scan(&page.DeleteTitle)
				if err == sql.ErrNoRows {
					http.NotFound(w, r)
					return
				}
				if err != nil {
					http.Error(w, "Could not load request", 500)
					return
				}
				w.Header().Set("Content-Type", "text/html; charset=utf-8")
				if err := requestsTemplate.ExecuteTemplate(w, "requests.html", page); err != nil {
					log.Printf("[requests] render: %v", err)
				}
				return
			}
			var result sql.Result
			switch action {
			case "archive":
				result, err = h.auth.db.Exec(`INSERT OR IGNORE INTO archived_sound_requests(request_id) SELECT id FROM sound_requests WHERE id=? AND (SELECT COUNT(*) FROM archived_sound_requests)<100`, id)
			case "restore":
				code, changeErr := h.changeStatus(id, "Requested", "")
				if code != 0 {
					http.Error(w, changeErr.Error(), code)
					return
				}
				destination := "/requests"
				if page.Archived {
					destination += "?view=archive"
				}
				http.Redirect(w, r, destination, http.StatusSeeOther)
				return
			case "confirm-delete":
				result, err = h.auth.db.Exec("DELETE FROM sound_requests WHERE id=?", id)
			}
			if err == nil {
				count, e := result.RowsAffected()
				err = e
				if err == nil && count == 0 {
					if action == "archive" {
						http.Error(w, "Could not archive this request. The archive holds up to 100 requests; restore or permanently delete old entries to make room. The request may already be archived or removed.", 409)
					} else {
						http.NotFound(w, r)
					}
					return
				}
			}

		case "status":
			if !page.Admin {
				http.Error(w, "Administrator access required", 403)
				return
			}
			id, e := strconv.ParseInt(r.PostForm.Get("id"), 10, 64)
			status := r.PostForm.Get("status")
			if e != nil || id <= 0 || (status != "Requested" && status != "In progress" && status != "Added" && status != "Declined") {
				http.Error(w, "Invalid request status", 400)
				return
			}
			code, changeErr := h.changeStatus(id, status, r.PostForm.Get("sound"))
			if code != 0 {
				http.Error(w, changeErr.Error(), code)
				return
			}

		default:
			http.Error(w, "Unknown action", 400)
			return
		}
		if err != nil {
			log.Printf("[requests] save: %v", err)
			http.Error(w, "Could not save request", 500)
			return
		}
		destination := "/requests"
		if page.Archived {
			destination += "?view=archive"
		}
		http.Redirect(w, r, destination, http.StatusSeeOther)
		return
	}
	rows, err := h.auth.db.Query(`SELECT id,title,source,notes,username,created_at,status,COALESCE((SELECT filename FROM request_sounds WHERE request_id=sound_requests.id),''),COALESCE((SELECT kind FROM sound_change_requests WHERE request_id=sound_requests.id),''),COALESCE((SELECT sound_name FROM sound_change_requests WHERE request_id=sound_requests.id),''),COALESCE((SELECT new_name FROM sound_change_requests WHERE request_id=sound_requests.id),'') FROM sound_requests WHERE EXISTS(SELECT 1 FROM archived_sound_requests WHERE request_id=sound_requests.id)=? ORDER BY CASE status WHEN 'Requested' THEN 0 WHEN 'In progress' THEN 1 ELSE 2 END,id DESC`, page.Archived)
	if err != nil {
		http.Error(w, "Could not load requests", 500)
		return
	}
	defer rows.Close()
	for rows.Next() {
		var item soundRequest
		if err := rows.Scan(&item.ID, &item.Title, &item.Source, &item.Notes, &item.Username, &item.Created, &item.Status, &item.Sound, &item.Kind, &item.Target, &item.NewName); err != nil {
			http.Error(w, "Could not load requests", 500)
			return
		}
		item.StatusLabel = item.Status
		if item.Kind != "" && item.Status == "Added" {
			item.StatusLabel = "Completed"
		}
		_, item.SoundAvailable = librarySoundName(h.directory, item.Sound)
		page.Requests = append(page.Requests, item)
	}
	if rows.Err() != nil {
		http.Error(w, "Could not load requests", 500)
		return
	}
	if page.SignedIn {
		files, err := os.ReadDir(h.directory)
		if err != nil {
			http.Error(w, "Could not load library sounds", 500)
			return
		}
		seen := map[string]bool{}
		for _, file := range files {
			if name, ok := librarySoundName(h.directory, file.Name()); ok {
				page.Sounds = append(page.Sounds, file.Name())
				if !seen[name] {
					page.LibraryNames = append(page.LibraryNames, name)
					seen[name] = true
				}
			}
		}
		sort.Slice(page.LibraryNames, func(i, j int) bool {
			return strings.ToLower(page.LibraryNames[i]) < strings.ToLower(page.LibraryNames[j])
		})
		sort.Slice(page.Sounds, func(i, j int) bool { return strings.ToLower(page.Sounds[i]) < strings.ToLower(page.Sounds[j]) })
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := requestsTemplate.ExecuteTemplate(w, "requests.html", page); err != nil {
		log.Printf("[requests] render: %v", err)
	}
}

// Commit status and archive membership together so a full archive cannot leave
// a completed request stranded in the backlog.
func (h *requestsHandler) changeStatus(id int64, status, sound string) (int, error) {
	tx, err := h.auth.db.Begin()
	if err != nil {
		return 500, fmt.Errorf("Could not save request")
	}
	defer tx.Rollback()
	var previous, kind string
	if err := tx.QueryRow("SELECT status,COALESCE((SELECT kind FROM sound_change_requests WHERE request_id=sound_requests.id),'') FROM sound_requests WHERE id=?", id).Scan(&previous, &kind); err != nil {
		if err == sql.ErrNoRows {
			return 404, fmt.Errorf("Request not found")
		}
		return 500, fmt.Errorf("Could not load request")
	}
	if status == "Added" && kind == "" {
		if _, ok := librarySoundName(h.directory, sound); !ok {
			return 400, fmt.Errorf("Choose an existing library sound before marking this request Added")
		}
	} else {
		sound = ""
	}
	if status == "Added" || status == "Declined" {
		var count, archived int
		if err := tx.QueryRow("SELECT COUNT(*),COALESCE(MAX(request_id=?),0) FROM archived_sound_requests", id).Scan(&count, &archived); err != nil {
			return 500, fmt.Errorf("Could not load archive")
		}
		if archived == 0 && count >= 100 {
			return 409, fmt.Errorf("Archive is full (100 requests). Restore or permanently delete an archived request before completing this one. No changes were saved.")
		}
		if _, err := tx.Exec("INSERT OR IGNORE INTO archived_sound_requests(request_id) VALUES(?)", id); err != nil {
			return 500, fmt.Errorf("Could not archive request")
		}
	} else {
		if _, err := tx.Exec("DELETE FROM archived_sound_requests WHERE request_id=?", id); err != nil {
			return 500, fmt.Errorf("Could not restore request")
		}
	}
	if _, err := tx.Exec("UPDATE sound_requests SET status=? WHERE id=?", status, id); err != nil {
		return 500, fmt.Errorf("Could not save status")
	}
	if sound == "" {
		_, err = tx.Exec("DELETE FROM request_sounds WHERE request_id=?", id)
	} else {
		_, err = tx.Exec("INSERT INTO request_sounds(request_id,filename) VALUES(?,?) ON CONFLICT(request_id) DO UPDATE SET filename=excluded.filename", id, sound)
	}
	if err != nil {
		return 500, fmt.Errorf("Could not save request sound")
	}
	if err := tx.Commit(); err != nil {
		return 500, fmt.Errorf("Could not save request")
	}
	return 0, nil
}

func (h *requestsHandler) createChange(kind, name, newName, notes string, session *uploadSession) error {
	tx, err := h.auth.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	title := "Request deletion: " + name
	if kind == "rename" {
		title = "Request rename: " + name
	}
	result, err := tx.Exec("INSERT INTO sound_requests(title,notes,user_id,username,created_at,status) VALUES(?,?,?,?,?,'Requested')", title, notes, session.ID, session.Username, time.Now().UTC().Format(time.RFC3339))
	if err != nil {
		return err
	}
	id, err := result.LastInsertId()
	if err != nil {
		return err
	}
	if _, err = tx.Exec("INSERT INTO sound_change_requests(request_id,kind,sound_name,new_name) VALUES(?,?,?,?)", id, kind, name, newName); err != nil {
		return err
	}
	return tx.Commit()
}
