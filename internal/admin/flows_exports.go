package admin

import (
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
)

var flowExportName = regexp.MustCompile(`^[A-Za-z0-9_-][A-Za-z0-9._-]{0,119}$`)

func (a *FlowsAPI) handleDownloadExport(w http.ResponseWriter, r *http.Request) {
	access, _ := RequestAccess(r.Context())
	if !access.Owner || access.OwnerAPIScope != "" {
		writeError(w, http.StatusForbidden, "owner_required", "Sign in as the owner to download a Flow export.")
		return
	}

	name := r.PathValue("filename")
	switch filepath.Ext(name) {
	case ".csv", ".json", ".xml", ".m3u", ".html":
	default:
		http.NotFound(w, r)
		return
	}
	if a.deps.ExportDir == "" || !flowExportName.MatchString(name) {
		http.NotFound(w, r)
		return
	}
	dir, err := os.Lstat(a.deps.ExportDir)
	if err != nil || !dir.IsDir() {
		http.NotFound(w, r)
		return
	}
	root, err := os.OpenRoot(a.deps.ExportDir)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer root.Close()
	openedDir, err := root.Stat(".")
	if err != nil || !os.SameFile(dir, openedDir) {
		http.NotFound(w, r)
		return
	}
	entry, err := root.Lstat(name)
	if err != nil || !entry.Mode().IsRegular() {
		http.NotFound(w, r)
		return
	}
	file, err := root.Open(name)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !os.SameFile(entry, info) {
		http.NotFound(w, r)
		return
	}

	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": name}))
	http.ServeContent(w, r, name, info.ModTime(), file)
}
