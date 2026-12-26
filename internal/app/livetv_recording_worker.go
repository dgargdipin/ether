package app

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/kindstream"
	"github.com/braedonsaunders/ether/internal/livetv/dvr"
)

func (a *App) openPlacedRecording(ctx context.Context, source core.PlayableSource) (kindstream.ByteSource, error) {
	if !a.liveTVRemote() || source.URL == "" || strings.ContainsAny(source.URL, "/\\") {
		return nil, core.ErrSourceUnavailable
	}
	endpoint, tr, err := a.liveTVTransport(ctx, true)
	if err != nil {
		if node := a.offlineLiveTVNodeName(ctx); node != "" {
			return nil, &core.RecordingNodeOfflineError{Node: node}
		}
		return nil, err
	}
	endpoint.Path = liveTVWorkerPath + "recording/" + source.URL
	rangeSource := source
	rangeSource.Pattern, rangeSource.URL = kindstream.PatternRange, endpoint.String()
	return kindstream.Open(ctx, rangeSource, kindstream.Deps{
		HTTP: &http.Client{Transport: tr, CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}},
		AllowHost: func(host string) bool { return host == endpoint.Hostname() },
	})
}

func (a *App) servePlacedRecording(w http.ResponseWriter, r *http.Request, id string) {
	if id == "" || strings.ContainsAny(id, "/\\") || a.liveDVRLibrary == nil {
		http.NotFound(w, r)
		return
	}
	rec, err := a.liveDVRLibrary.store.Recording(r.Context(), id)
	if err != nil || (rec.Status != dvr.JobCompleted && rec.Status != dvr.JobPartial) {
		http.NotFound(w, r)
		return
	}
	rootPath := a.liveTVDVRSettings().Dir
	rel, err := filepath.Rel(rootPath, rec.Path)
	if err != nil || !filepath.IsLocal(rel) || rel == "." {
		http.NotFound(w, r)
		return
	}
	root, err := os.OpenRoot(rootPath)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer root.Close()
	file, err := root.Open(rel)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "video/mp2t")
	w.Header().Set("Cache-Control", "no-store")
	http.ServeContent(w, r, info.Name(), info.ModTime(), file)
}

// offlineLiveTVNodeName names the dedicated Live TV node when it is not a live
// placement candidate, for messages about recordings kept on its disk. It
// returns "" when no dedicated node is set or it is available.
func (a *App) offlineLiveTVNodeName(ctx context.Context) string {
	if !a.clustered() {
		return ""
	}
	id := a.cfg.Get().LiveTV.NodeID
	if id == "" {
		return ""
	}
	read, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	nodes, err := a.cluster.AllNodes(read)
	if err != nil || liveTVDedicatedAvailable(nodes, id) {
		return ""
	}
	for _, n := range nodes {
		if n.ID == id && strings.TrimSpace(n.Name) != "" {
			return strings.TrimSpace(n.Name)
		}
	}
	return id
}
