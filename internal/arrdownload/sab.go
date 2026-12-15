package arrdownload

import (
	"net/http"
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
			err = h.Backend.Delete(r.Context(), c, core.ProtocolUsenet, strings.Split(r.Form.Get("value"), ","), r.Form.Get("del_files") == "1" || strings.EqualFold(r.Form.Get("del_files"), "true"))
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
			var filename string
			filename, g.Data, err = upload(r, "name")
			if g.Name == "" {
				g.Name = filename
			}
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
		filter := historyPage(r.Form.Get("start"), r.Form.Get("limit"))
		filter.Category = r.Form.Get("category")
		if ids := r.Form.Get("nzo_ids"); ids != "" {
			filter.IDs = strings.Split(ids, ",")
		}
		jobs, err := h.Backend.History(r.Context(), c, core.ProtocolUsenet, filter)
		if err != nil {
			clientError(w, errDownloadHistory)
			return
		}
		for _, job := range jobs {
			state := "Completed"
			if job.Failure != "" {
				state = "Failed"
			}
			out = append(out, map[string]any{"nzo_id": job.ID, "name": job.Name, "category": job.Category,
				"status": state, "storage": job.Path, "fail_message": job.Failure, "bytes": job.byteSize()})
		}
	}
	respond(w, map[string]any{mode: map[string]any{"slots": out, "noofslots": len(out), "default_root_folder": c.Path}})
}
