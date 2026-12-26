package app

import (
	"context"
	"crypto/tls"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/events"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontends/vela"
	"github.com/braedonsaunders/ether/internal/nodewire"
	"github.com/braedonsaunders/ether/internal/nodewire/outbound"
	"github.com/braedonsaunders/ether/internal/operatorpolicy"
	"github.com/braedonsaunders/ether/internal/sessions"
	"github.com/braedonsaunders/ether/internal/transcode"
)

func (a *App) velaPreparedDownloads(playback core.Playback) *velaPreparedDownloadDeps {
	remuxer, ok := a.downloadRemuxer.(*transcode.DownloadRemuxer)
	if !ok || remuxer == nil || a.mediaFiles == nil || a.cache == nil || a.db == nil {
		return nil
	}
	writable := a.mediaFiles.ProbeWritable()
	sharedMedia := a.cache.Shared() && a.cache.NASDiskUsage() == nil
	return &velaPreparedDownloadDeps{
		Pool: a.mediaFiles, PoolReady: func() bool {
			c := a.cfg.Read()
			return writable && c.OperatorPolicy().Allows(operatorpolicy.PersistentCache) && c.EffectiveCache().Mode != "off" &&
				a.cache.HasDiskBackend() && (!sharedMedia || a.cache.CheckVolume() == nil) && a.mediaFiles.Writable()
		},
		Node: a.cacheNodeID(), PoolID: a.cache.MediaPoolID(), SharedPool: sharedMedia,
		Encoder: remuxer, WithSource: (sessions.DownloadJob{Playback: playback}).WithExactSource, KindSource: a.kindSourceFunc(),
		Viewer: func(ctx context.Context, id int64) (*core.Viewer, error) {
			return (surfaceIdentity{users: a.users}).ActiveUser(ctx, id)
		},
		Forward: a.forwardVelaDownload,
		ReachNode: func(ctx context.Context, node string) bool {
			_, _, ok := a.velaDownloadPeer(ctx, node)
			return ok
		},
		Failure: func(key core.RatingKey, viewer int64, id, code, name string) {
			if a.eventBus == nil {
				return
			}
			_ = a.eventBus.PublishTyped(events.EventPlaybackSessionFailed, events.PlaybackSessionFailedPayload{
				Stage:      "download",
				ReasonCode: code, Reason: vela.PreparedDownloadMessage(code), Error: vela.PreparedDownloadMessage(code),
				PlaybackSessionContext: events.PlaybackSessionContext{
					TitleKey: key.String(), TitleName: name,
					Viewer: events.PlaybackViewerContext{ID: viewer},
					Client: events.PlaybackClientContext{ID: id, Product: "Vela", Protocol: "vela"},
				},
			}, events.WithCorrelation(events.Correlation{ViewerID: viewer, TitleID: key.String(), SessionID: id}))
		},
	}
}

func (a *App) velaDownloadPeer(ctx context.Context, node string) (nodewire.Identity, string, bool) {
	if a.deployment == nil || a.deployment.getGuard() == nil || a.cluster == nil {
		return nodewire.Identity{}, "", false
	}
	peers, err := a.cluster.Nodes(ctx)
	if err != nil {
		return nodewire.Identity{}, "", false
	}
	for _, peer := range peers {
		if peer.ID != node || peer.InternalAddress == "" || peer.Incarnation == "" {
			continue
		}
		id := nodewire.Identity{Cluster: a.cfg.Read().Server.MachineIdentifier, NodeID: node, Boot: peer.Incarnation}
		if a.privateMemberRole(ctx, id, config.RoleServer) == nil {
			return id, peer.InternalAddress, true
		}
	}
	return nodewire.Identity{}, "", false
}

func (a *App) forwardVelaDownload(w http.ResponseWriter, r *http.Request, node string) bool {
	peer, endpoint, ok := a.velaDownloadPeer(r.Context(), node)
	if !ok {
		return false
	}
	origin, err := url.Parse(endpoint)
	if err != nil {
		return false
	}
	hostname := origin.Hostname()
	guard := a.deployment.getGuard()
	if guard == nil {
		return false
	}
	conf, err := guard.ClientTLS(peer, hostname)
	if err != nil {
		return false
	}
	transport, err := outbound.New(endpoint, conf, 5*time.Second, func(ctx context.Context, state tls.ConnectionState) error {
		return guard.RecheckServer(ctx, state, peer, hostname)
	})
	if err != nil {
		return false
	}
	defer transport.CloseIdleConnections()
	origin.Path = "/vela/v0/download/" + r.PathValue("ticket")
	if track := r.PathValue("track"); track != "" {
		if strings.ContainsAny(track, "/\\") {
			return false
		}
		origin.Path += "/subtitles/" + track
	}
	req, err := http.NewRequestWithContext(r.Context(), r.Method, origin.String(), nil)
	if err != nil {
		return false
	}
	for _, key := range []string{"Range", "If-Range", "If-Match", "If-None-Match"} {
		if value := r.Header.Get(key); value != "" {
			req.Header.Set(key, value)
		}
	}
	resp, err := transport.RoundTrip(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	for _, key := range []string{"Accept-Ranges", "Content-Type", "Content-Length", "Content-Range", "Content-Disposition", "ETag", "Retry-After", "Cache-Control", "X-Content-Type-Options"} {
		for _, value := range resp.Header.Values(key) {
			w.Header().Add(key, value)
		}
	}
	w.WriteHeader(resp.StatusCode)
	if r.Method != http.MethodHead {
		if _, err := io.Copy(w, resp.Body); err != nil && r.Context().Err() == nil {
			panic(http.ErrAbortHandler)
		}
	}
	return true
}

func (a *App) receiveVelaDownload(w http.ResponseWriter, r *http.Request, peer nodewire.Identity) {
	path := strings.Split(strings.TrimPrefix(r.URL.Path, "/vela/v0/download/"), "/")
	allowed := len(path) == 1 || len(path) == 3 && path[1] == "subtitles" && path[2] != ""
	if a.privateMemberRole(r.Context(), peer, config.RoleServer) != nil ||
		(r.Method != http.MethodGet && r.Method != http.MethodHead) || !allowed || a.frontends == nil {
		http.NotFound(w, r)
		return
	}
	inst, ok := a.frontends.registry.Instance(frontend.Protocol("vela"))
	if !ok {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	inst.Handler().ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), forwardedVelaDownloadKey{}, true)))
}
