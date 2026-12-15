package arrdownload

import (
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func (h Handler) qb(w http.ResponseWriter, r *http.Request, c Connection, action string) {
	if action == "auth/login" {
		if r.Method != http.MethodPost || form(r) != nil || r.Form.Get("username") != "ether" || !equal(r.Form.Get("password"), c.Secret) {
			http.Error(w, "Fails.", http.StatusForbidden)
			return
		}
		http.SetCookie(w, &http.Cookie{Name: "SID", Value: sign(c.Secret, "qb-session"), Path: Prefix + c.ID + "/qb", HttpOnly: true, SameSite: http.SameSiteStrictMode, Secure: r.TLS != nil})
		_, _ = io.WriteString(w, "Ok.")
		return
	}
	cookie, err := r.Cookie("SID")
	if err != nil || !equal(cookie.Value, sign(c.Secret, "qb-session")) {
		http.Error(w, "Forbidden", http.StatusForbidden)
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	switch action {
	case "torrents/add", "torrents/delete", "torrents/setCategory", "torrents/createCategory", "torrents/setShareLimits", "torrents/topPrio", "torrents/setForceStart", "torrents/addTags":
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		if err := form(r); err != nil {
			clientError(w, err)
			return
		}
		if r.MultipartForm != nil {
			defer r.MultipartForm.RemoveAll()
		}
		h.qbMutation(w, r, c, action)
	case "app/version":
		_, _ = io.WriteString(w, "v4.6.7")
	case "app/webapiVersion":
		_, _ = io.WriteString(w, "2.9.3")
	case "app/preferences":
		respond(w, map[string]any{"save_path": c.Path, "temp_path_enabled": false, "dht": true, "max_ratio_enabled": true, "max_ratio": 0, "max_ratio_act": 0})
	case "torrents/categories":
		names, err := h.Backend.Categories(r.Context(), c)
		if err != nil {
			clientError(w, err)
			return
		}
		categories := map[string]any{Category: map[string]string{"name": Category, "savePath": c.Path}}
		for _, name := range names {
			categories[name] = map[string]string{"name": name, "savePath": c.Path}
		}
		respond(w, categories)
	case "torrents/info", "torrents/properties", "torrents/files":
		h.qbJobs(w, r, c, action)
	default:
		http.NotFound(w, r)
	}
}

func (h Handler) qbMutation(w http.ResponseWriter, r *http.Request, c Connection, action string) {
	category := r.Form.Get("category")
	hashes := strings.Split(strings.ToLower(r.Form.Get("hashes")), "|")
	var err error
	switch action {
	case "torrents/add":
		g := Grab{Protocol: core.ProtocolTorrent, Category: category, URL: strings.TrimSpace(r.Form.Get("urls"))}
		if g.URL == "" {
			g.Name, g.Data, err = upload(r, "torrents")
		}
		if err == nil {
			_, err = h.Backend.Add(r.Context(), c, g)
		}
		if err != nil {
			// Both arrs treat a later qBittorrent error state as Warning.
			// Reject the add itself so it can't be recorded as a successful grab.
			http.Error(w, fmt.Sprintf("Ether rejected the torrent: %s", err), http.StatusUnprocessableEntity)
			return
		}
		_, _ = io.WriteString(w, "Ok.")
	case "torrents/delete":
		err = h.Backend.Delete(r.Context(), c, core.ProtocolTorrent, hashes, r.Form.Get("deleteFiles") != "false")
	case "torrents/setCategory":
		err = h.Backend.SetCategory(r.Context(), c, hashes, category)
	case "torrents/createCategory":
		if !validCategory(category) {
			err = errCategory
		} else {
			err = h.Backend.CreateCategory(r.Context(), c, category)
		}
	case "torrents/topPrio":
		w.WriteHeader(http.StatusConflict) // Queueing is disabled.
		return
	// There is no local torrent to seed or prioritize.
	case "torrents/setShareLimits", "torrents/setForceStart", "torrents/addTags":
	}
	if err != nil {
		clientError(w, err)
	}
}

func (h Handler) qbJobs(w http.ResponseWriter, r *http.Request, c Connection, action string) {
	query := r.URL.Query()
	filter := historyPage(query.Get("offset"), query.Get("limit"))
	filter.CompletedOnly = true
	if action == "torrents/info" {
		filter.Category = query.Get("category")
		if hashes := query.Get("hashes"); hashes != "" {
			filter.IDs = strings.Split(strings.ToLower(hashes), "|")
		}
	} else {
		id := strings.ToLower(query.Get("hash"))
		if !validID(id) {
			http.NotFound(w, r)
			return
		}
		filter = HistoryFilter{IDs: []string{id}, Limit: 1, CompletedOnly: true}
	}
	jobs, err := h.Backend.History(r.Context(), c, core.ProtocolTorrent, filter)
	if err != nil {
		clientError(w, errDownloadHistory)
		return
	}
	out := []map[string]any{}
	if action != "torrents/info" {
		if len(jobs) == 0 {
			http.NotFound(w, r)
			return
		}
		job := jobs[0]
		if action == "torrents/properties" {
			respond(w, map[string]any{"save_path": c.Path, "seeding_time": 0, "addition_date": time.Now().Unix()})
			return
		}
		for i, file := range job.Files {
			out = append(out, map[string]any{"index": i, "name": job.ID + "/" + job.Name + "/" + streamFilename(file.Name), "size": file.Size, "progress": 1, "priority": 1})
		}
		respond(w, out)
		return
	}
	for _, job := range jobs {
		size := job.byteSize()
		out = append(out, map[string]any{
			"hash": job.ID, "name": job.Name, "category": job.Category, "state": "pausedUP",
			"save_path": c.Path, "content_path": job.Path, "size": size, "total_size": size,
			"progress": 1, "amount_left": 0, "ratio": 0, "ratio_limit": 0, "eta": 0,
		})
	}
	respond(w, out)
}
