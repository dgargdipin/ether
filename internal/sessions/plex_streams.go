package sessions

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/auth"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/egress"
	"github.com/braedonsaunders/ether/internal/frontend"
)

const maxPlexStreamRefs = 200_000

// StreamTable is the visible-id map. Plex offer ids are not stored here.
type StreamTable struct {
	mu   sync.Mutex
	byID map[int64]adapterStreamRef
}

type adapterStreamRef struct {
	binding StreamBinding
	slot    string
}

// NewStreamTable is the visible-id map used by the broker and by Plex
// fixtures that have no broker mounted.
func NewStreamTable() *StreamTable {
	return &StreamTable{byID: map[int64]adapterStreamRef{}}
}

// WireID lives in internal/frontend (host_sessions_experience.go);
// this alias keeps the broker's stream table on the same ids.
var WireID = frontend.WireID

func adapterStreamSlot(index int, info core.StreamInfo) string {
	if info.External && info.ExternalURL != "" {
		return "external/" + info.ExternalURL
	}
	if info.Type == "subtitle" {
		return frontend.SubtitleDescriptorSlot(info)
	}
	if info.Type == "audio" {
		raw, _ := json.Marshal([]any{index, info.Type, info.Language, info.Codec, info.Channels, info.Title, info.Forced, info.External, info.ExternalURL})
		return "track-v2/" + string(raw)
	}
	return strconv.Itoa(index)
}

func adapterSameStream(a, b core.StreamInfo) bool {
	return a.Type == b.Type && a.Codec == b.Codec && a.Language == b.Language &&
		a.Channels == b.Channels && a.Title == b.Title && a.Forced == b.Forced &&
		a.External == b.External && a.ExternalURL == b.ExternalURL
}

// Bind assigns or reuses the wire id for this slot. It does not authorize.
func (t *StreamTable) Bind(binding StreamBinding) (int64, error) {
	if t == nil {
		return 0, core.ErrNotAvailable
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(t.byID) >= maxPlexStreamRefs {
		t.byID = map[int64]adapterStreamRef{}
	}
	if wire := core.PreparedSubtitleWireKey(binding.Info.ExternalURL); binding.Info.External && wire != "" {
		// Only store the public match key. OpenPreparedSubtitle resolves it
		// within the authorized viewer and current source for each read.
		binding.Info.ExternalURL = wire
		binding.PartID = 0
		binding.DistinguishSubtitleIndex = false
	}
	slot := adapterStreamSlot(binding.Index, binding.Info)
	if binding.Estimated && binding.Info.Type == "audio" {
		// An estimate can have the same descriptor as a real track that
		// won't be selected. Reserve its ID for per-client remapping once
		// the real tracks arrive.
		slot = "estimated/" + slot
	}
	if binding.DistinguishSubtitleIndex {
		slot = "subtitle-index/" + strconv.Itoa(binding.Info.Index) + "/" + slot
	}
	if binding.PartID != 0 {
		slot = "part/" + strconv.FormatInt(binding.PartID, 10) + "/" + slot
	}
	id := WireID(binding.Key, slot)
	for {
		ref, ok := t.byID[id]
		if !ok || (ref.binding.Key == binding.Key && ref.slot == slot && adapterSameStream(ref.binding.Info, binding.Info)) {
			if ok && binding.SessionID != "" {
				ref.binding.SessionID = binding.SessionID
				ref.binding.Index = binding.Index
				ref.binding.Info = binding.Info
				ref.binding.WireID = id
				if !binding.Estimated {
					ref.binding.Estimated = false
				}
				t.byID[id] = ref
				return id, nil
			}
			stored := binding
			stored.WireID = id
			if ok {
				if stored.SessionID == "" {
					stored.SessionID = ref.binding.SessionID
				}
				stored.Estimated = ref.binding.Estimated && binding.Estimated
			}
			t.byID[id] = adapterStreamRef{binding: stored, slot: slot}
			return id, nil
		}
		id++
	}
}

// Lookup reports the binding. False means the id was never bound.
func (t *StreamTable) Lookup(id int64) (StreamBinding, bool) {
	if t == nil || id == 0 {
		return StreamBinding{}, false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	ref, ok := t.byID[id]
	return ref.binding, ok
}

// BindStream assigns the visible id. WireID on the binding must be zero.
// Library metadata calls this before a viewer is known, so it does not
// authorize. Resolve and Open do.
func (b *Broker) BindStream(_ context.Context, access frontend.SessionAccess, binding StreamBinding) (int64, error) {
	if b == nil || !b.policy(access.Protocol).ExternalAdmission || binding.WireID != 0 {
		return 0, core.ErrUnauthorized
	}
	return b.adapterStreams.Bind(binding)
}

// ResolveStream returns a bound stream. An unknown id is ErrNotFound.
// A viewer who may not play is ErrUnauthorized, not a miss.
func (b *Broker) ResolveStream(ctx context.Context, access frontend.SessionAccess, wireID int64) (StreamBinding, error) {
	if b == nil || !b.policy(access.Protocol).ExternalAdmission || wireID == 0 {
		return StreamBinding{}, core.ErrUnauthorized
	}
	binding, ok := b.adapterStreams.Lookup(wireID)
	if !ok {
		return StreamBinding{}, core.ErrNotFound
	}
	viewer, err := b.confirmPlex(ctx, access)
	if err != nil {
		return StreamBinding{}, err
	}
	// The wire id is shared by every viewer of the title. A session id
	// attached after Open is returned only to the viewer who owns it.
	if binding.SessionID != "" && !b.adapterSessionOwned(binding.SessionID, viewer.ID) {
		binding.SessionID = ""
	}
	return binding, nil
}

// OpenSidecar returns an external sidecar only after the acceptance,
// fenced policy, stream binding, and session agree. Failure returns no reader.
func (b *Broker) OpenSidecar(ctx context.Context, access frontend.SessionAccess, receipt auth.Acceptance, wireID int64) (io.ReadCloser, core.StreamInfo, error) {
	if b == nil || !b.policy(access.Protocol).ExternalAdmission {
		return nil, core.StreamInfo{}, core.ErrUnauthorized
	}
	if b.deps.ReceiptCurrent != nil && (!receipt.Valid() || b.deps.ReceiptCurrent(ctx, receipt) != nil) {
		return nil, core.StreamInfo{}, core.ErrUnauthorized
	}
	binding, err := b.ResolveStream(ctx, access, wireID)
	if err != nil {
		return nil, core.StreamInfo{}, err
	}
	viewer, err := b.confirmPlex(ctx, access)
	if err != nil {
		return nil, core.StreamInfo{}, err
	}
	if b.deps.Lookup != nil {
		if _, err := b.deps.Lookup(core.WithLiveApp(ctx, string(access.Protocol)), viewer, core.Device{}, binding.Key); err != nil {
			return nil, core.StreamInfo{}, core.ErrNotFound
		}
	}
	if !binding.Info.External || binding.Info.ExternalURL == "" || binding.Info.Type != "subtitle" {
		return nil, core.StreamInfo{}, core.ErrNotFound
	}
	if core.IsPreparedSourceTrack(binding.Info.ExternalURL) {
		if b.deps.Playback == nil || b.deps.OpenPreparedSubtitle == nil {
			return nil, core.StreamInfo{}, core.ErrNotFound
		}
		ps := b.preparedPlexSubtitleSession(viewer.ID, access.Device.ID, binding)
		if ps == nil {
			return nil, core.StreamInfo{}, core.ErrNotFound
		}
		_, format := frontend.StreamServeFrom(ctx)
		if format == "" {
			format = "srt"
		}
		reader, actual, err := b.deps.OpenPreparedSubtitle(ctx, ps, binding.Info.ExternalURL, format)
		info := binding.Info
		if actual != "" {
			info.Codec = actual
		}
		return reader, info, err
	}
	var sess *brokerSession
	if binding.SessionID != "" {
		b.mu.Lock()
		sess = b.sessions[binding.SessionID]
		b.mu.Unlock()
	}
	if sess == nil {
		sess = b.activeSidecarSession(viewer.ID, access.Device.ID, binding.Key)
	}
	source := b.playSource(sess)
	if source == "" {
		source = b.activePlaybackSource(viewer.ID, access.Device.ID, binding.Key)
	}
	reader, info, err := b.openExternalSidecar(ctx, source, binding.Info)
	if err != nil || reader == nil {
		if reader != nil {
			_ = reader.Close()
		}
		if err == nil {
			err = core.ErrNotFound
		}
		return nil, core.StreamInfo{}, err
	}
	return reader, info, nil
}

func (b *Broker) preparedPlexSubtitleSession(viewer int64, deviceID string, binding StreamBinding) *core.PlaySession {
	if deviceID != "" {
		ps, ok := b.deps.Playback.SessionFor(viewer, deviceID, binding.Key)
		if !ok || ps == nil || ps.PreparedOnly || ps.UserID != viewer || ps.ClientID != deviceID || ps.Key != binding.Key {
			return nil
		}
		return ps
	}
	// Native Plex subtitle loaders can send only the account token. Use
	// the uniquely matching source already opened by that viewer. A
	// supplied device identifier is never allowed to take this path.
	if b.deps.MatchesPreparedSubtitle == nil {
		return nil
	}
	var match *core.PlaySession
	for _, ps := range b.deps.Playback.Sessions() {
		if ps == nil || ps.PreparedOnly || ps.UserID != viewer || ps.Key != binding.Key ||
			!b.deps.MatchesPreparedSubtitle(ps, binding.Info.ExternalURL) {
			continue
		}
		if match != nil {
			return nil
		}
		match = ps
	}
	return match
}

func (b *Broker) activeSidecarSession(viewer int64, deviceID string, key core.RatingKey) *brokerSession {
	b.mu.Lock()
	defer b.mu.Unlock()
	var fallback *brokerSession
	for _, s := range b.sessions {
		if s == nil || s.public.ViewerID != viewer || s.public.Item != key {
			continue
		}
		if deviceID != "" && s.clientID == deviceID {
			return s
		}
		if fallback == nil {
			fallback = s
		}
	}
	return fallback
}

func (b *Broker) activePlaybackSource(viewer int64, deviceID string, key core.RatingKey) string {
	if b.deps.Playback == nil {
		return ""
	}
	var found *core.PlaySession
	if deviceID != "" {
		if ps, ok := b.deps.Playback.SessionFor(viewer, deviceID, key); ok && ps != nil && !ps.PreparedOnly {
			found = ps
		}
	}
	if found == nil {
		for _, ps := range b.deps.Playback.Sessions() {
			if ps == nil || ps.PreparedOnly || ps.UserID != viewer || ps.Key != key {
				continue
			}
			if deviceID != "" && ps.ClientID == deviceID {
				found = ps
				break
			}
			if found == nil {
				found = ps
			}
		}
	}
	if found == nil {
		return ""
	}
	if keyer, ok := b.deps.Playback.(interface{ SourceKey(string) string }); ok && found.ID != "" {
		if k := keyer.SourceKey(found.ID); k != "" {
			return k
		}
	}
	if found.Resolution != nil && found.Resolution.Release.ID != "" {
		return found.Resolution.Release.ID
	}
	return found.ID
}

func (b *Broker) confirmPlex(ctx context.Context, access frontend.SessionAccess) (*core.Viewer, error) {
	return b.confirmCurrent(ctx, access.Viewer, core.ClientCaps{Remote: adapterServeRemote(ctx)})
}

func (b *Broker) adapterSessionOwned(id string, viewer int64) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	s := b.sessions[id]
	return s != nil && b.policy(s.public.Protocol).ExternalAdmission && s.public.ViewerID == viewer
}

func (b *Broker) openExternalSidecar(ctx context.Context, source string, info core.StreamInfo) (io.ReadCloser, core.StreamInfo, error) {
	src := info.ExternalURL
	if strings.HasPrefix(src, "ether-subtitle:") {
		_, format := frontend.StreamServeFrom(ctx)
		if format == "" {
			format = "srt"
		}
		var (
			reader io.ReadCloser
			actual string
			err    error
		)
		if source != "" && b.deps.OpenSubtitleFrom != nil {
			reader, actual, err = b.deps.OpenSubtitleFrom(src, format, source)
		} else if b.deps.OpenSubtitle == nil {
			return nil, core.StreamInfo{}, core.ErrNotAvailable
		} else {
			reader, actual, err = b.deps.OpenSubtitle(src, format)
		}
		if err != nil {
			return nil, core.StreamInfo{}, err
		}
		if actual != "" {
			info.Codec = actual
		}
		return reader, info, nil
	}
	u, err := url.Parse(src)
	if err == nil && (u.Scheme == "http" || u.Scheme == "https") {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, src, nil)
		if err != nil {
			return nil, core.StreamInfo{}, err
		}
		resp, err := adapterSidecarClient.Do(req)
		if err != nil {
			return nil, core.StreamInfo{}, err
		}
		if resp.StatusCode != http.StatusOK {
			_ = resp.Body.Close()
			return nil, core.StreamInfo{}, core.ErrNotFound
		}
		return resp.Body, info, nil
	}
	path := src
	if err == nil && u.Scheme == "file" {
		path = u.Path
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, core.StreamInfo{}, core.ErrNotFound
	}
	st, err := f.Stat()
	if err != nil || st.IsDir() {
		_ = f.Close()
		return nil, core.StreamInfo{}, core.ErrNotFound
	}
	return f, info, nil
}

var adapterSidecarClient = egress.Client(egress.CapDirect, 20*time.Second)

// StreamBinding and the PlexServe context helpers live in
// internal/frontend (host_sessions_experience.go).
type StreamBinding = frontend.StreamBinding

var WithStreamServe = frontend.WithStreamServe

func adapterServeRemote(ctx context.Context) bool {
	remote, _ := frontend.StreamServeFrom(ctx)
	return remote
}
