package arrdownload

import (
	"net/http"
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
)

func (h Handler) sab(w http.ResponseWriter, r *http.Request, c Connection) {
	if r.Method != http.MethodGet && r.Method != http.MethodPost {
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
	if !equal(r.Form.Get("apikey"), c.Secret) {
		http.Error(w, "Forbidden", http.StatusForbidden)
		return
	}
	mode := r.Form.Get("mode")
	var err error
	switch mode {
	case "version":
		respond(w, map[string]string{"version": "4.5.0"})
	case "get_config":
		respond(w, map[string]any{"config": map[string]any{
			"misc":       map[string]any{"complete_dir": c.Path, "download_dir": c.Path, "pre_script": "None", "enable_recursive": true},
			"categories": []map[string]any{{"name": Category, "dir": "", "script": "None", "pp": 3}},
		}})
	case "fullstatus":
		respond(w, map[string]any{"status": map[string]any{"complete_dir": c.Path}})
	case "queue", "history":
		if r.Form.Get("name") == "delete" {
			err = h.Backend.Delete(r.Context(), c, core.ProtocolUsenet, strings.Split(r.Form.Get("value"), ","), true)
			if err == nil {
				respond(w, map[string]bool{"status": true})
			}
			break
		}
		h.sabJobs(w, r, c, mode)
	case "addurl", "addfile":
		g := Grab{Protocol: core.ProtocolUsenet, Category: r.Form.Get("cat")}
		g.Name = r.Form.Get("nzbname")
		if mode == "addfile" {
			g.Name, g.Data, err = upload(r, "name")
		} else {
			g.URL = r.Form.Get("name")
		}
		if err != nil {
			break
		}
		var job Job
		job, err = h.Backend.Add(r.Context(), c, g)
		if err == nil {
			respond(w, map[string]any{"status": true, "nzo_ids": []string{job.ID}})
		}
	default:
		http.NotFound(w, r)
	}
	if err != nil {
		respond(w, map[string]any{"status": false, "error": err.Error()})
	}
}

func (h Handler) sabJobs(w http.ResponseWriter, r *http.Request, c Connection, mode string) {
	out := []map[string]any{}
	if mode == "history" {
		jobs, err := h.Backend.List(r.Context(), c, core.ProtocolUsenet)
		if err != nil {
			clientError(w, err)
			return
		}
		for _, job := range jobs {
			if category := r.Form.Get("category"); category != "" && category != job.Category {
				continue
			}
			state := "Completed"
			if job.Failure != "" {
				state = "Failed"
			}
			var size int64
			for _, f := range job.Files {
				size += f.Size
			}
			out = append(out, map[string]any{"nzo_id": job.ID, "name": job.Name, "category": job.Category,
				"status": state, "storage": job.Path, "fail_message": job.Failure, "bytes": size})
		}
		start, _ := strconv.Atoi(r.Form.Get("start"))
		limit, _ := strconv.Atoi(r.Form.Get("limit"))
		out = out[min(max(start, 0), len(out)):]
		if limit > 0 && limit < len(out) {
			out = out[:limit]
		}
	}
	respond(w, map[string]any{mode: map[string]any{"slots": out, "noofslots": len(out), "default_root_folder": c.Path}})
}
