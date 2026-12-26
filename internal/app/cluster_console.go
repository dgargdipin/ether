package app

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"time"

	"github.com/braedonsaunders/ether/internal/admin"
	"github.com/braedonsaunders/ether/internal/clusterplayback"
	"github.com/braedonsaunders/ether/internal/core"
)

// Mounted with the existing authenticated owner cluster API. Read-only and
// deliberately excludes grants, private URLs, viewer IDs and source revisions.
func (a *App) clusterConsoleHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		if access, ok := admin.RequestAccess(r.Context()); !ok || !access.Owner {
			http.Error(w, `{"error":"owner_required"}`, http.StatusUnauthorized)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
		defer cancel()
		out := struct {
			SampledAt   time.Time                       `json:"sampledAt"`
			Assignments []clusterplayback.Assignment    `json:"assignments"`
			Events      []clusterplayback.RecoveryEvent `json:"events"`
			Truncated   bool                            `json:"truncated"`
		}{SampledAt: time.Now().UTC(), Assignments: []clusterplayback.Assignment{}, Events: []clusterplayback.RecoveryEvent{}}
		if pb := a.deployment.getPlayback(); pb != nil {
			if reader, ok := pb.(interface {
				Assignments(context.Context) ([]clusterplayback.Assignment, error)
			}); ok {
				assignments, err := reader.Assignments(ctx)
				if err != nil {
					http.Error(w, `{"error":"assignments_unavailable"}`, 503)
					return
				}
				out.Truncated = len(assignments) > 200
				if out.Truncated {
					assignments = assignments[:200]
				}
				if assignments != nil {
					for i := range assignments {
						if assignments[i].Playback == nil {
							assignments[i].Playback = a.clusterPlaybackDisplay(ctx, assignments[i].SessionID, assignments[i].Generation)
							if assignments[i].Playback == nil {
								assignments[i].Playback = a.clusterPlaybackDisplayFromPlay(ctx, assignments[i].PlayID)
							}
							if assignments[i].Playback == nil {
								assignments[i].Playback = &clusterplayback.PlaybackDisplay{}
							}
							if assignments[i].Playback.Viewer == "" && a.users != nil && assignments[i].ViewerID > 0 {
								if viewer, err := a.users.User(ctx, assignments[i].ViewerID); err == nil && viewer != nil {
									assignments[i].Playback.Viewer = viewer.Username
								}
							}
						}
					}
					out.Assignments = assignments
				}
			}
			if reader, ok := pb.(clusterplayback.RecoveryEventReader); ok {
				events, err := reader.RecoveryEvents(ctx, 100)
				if err != nil {
					http.Error(w, `{"error":"recovery_unavailable"}`, 503)
					return
				}
				if len(events) > 100 {
					events = events[:100]
				}
				if events != nil {
					out.Events = events
				}
			}
		}
		_ = json.NewEncoder(w).Encode(out)
	})
}

// Project only display facts out of the durable protocol snapshot. The opaque
// credential-bearing object is never returned, logged or restored for serving.
func (a *App) clusterPlaybackDisplay(ctx context.Context, id string, generation int64) *clusterplayback.PlaybackDisplay {
	var raw string
	if a.db == nil || a.db.QueryRowContext(ctx, `SELECT binding FROM clusterplayback_plex_bindings WHERE session=? AND generation=?`, id, generation).Scan(&raw) != nil {
		return nil
	}
	return clusterPlaybackDisplayJSON(raw)
}
func clusterPlaybackDisplayJSON(raw string) *clusterplayback.PlaybackDisplay {
	if len(raw) > 256<<10 {
		return nil
	}
	var snapshot struct {
		Source struct {
			TitleName, Username string
			Key                 core.RatingKey
			Client              core.ClientCaps
			Info                core.MediaInfo
		}
		Binding struct {
			Key      core.RatingKey
			Decision core.Decision
		}
	}
	if json.Unmarshal([]byte(raw), &snapshot) != nil {
		return nil
	}
	source, decision := snapshot.Source, snapshot.Binding.Decision
	d := &clusterplayback.PlaybackDisplay{Protocol: string(source.Client.Protocol), Decision: decision.Kind, VideoCopy: decision.VideoCopy, AudioCopy: decision.AudioCopy, Title: source.TitleName, Viewer: source.Username, Device: source.Client.DeviceName, App: source.Client.Product, BitrateKbps: decision.BitrateKbps}
	key := source.Key
	if key == 0 {
		key = snapshot.Binding.Key
	}
	if key != 0 {
		d.TitleKey = key.String()
	}
	if d.Device == "" {
		d.Device = source.Client.Device
	}
	height := 0
	if video := source.Info.Video(); video != nil {
		height = video.Height
		if decision.VideoCopy {
			decision.VideoCodec = video.Codec
		} else if decision.MaxHeight > 0 && decision.MaxHeight < height {
			height = decision.MaxHeight
		}
	}
	d.Video = videoLabel(decision.VideoCodec, height, "")
	return d
}

// clusterPlaybackDisplayFromPlay enriches non-Plex (Web/Jellyfin/Emby/Vela/Silo)
// remote assignments from the live playback session (local or cluster registry)
// or persisted stats_plays row when clusterplayback_plex_bindings has no entry.
func (a *App) clusterPlaybackDisplayFromPlay(ctx context.Context, playID string) *clusterplayback.PlaybackDisplay {
	if playID == "" {
		return nil
	}
	if a.playback != nil {
		if ps, ok := a.playback.Session(playID); ok && ps != nil {
			return playbackDisplayFromSession(ps)
		}
	}
	if a.brokerPlayback != nil {
		if ps, ok := a.brokerPlayback.Session(playID); ok && ps != nil {
			return playbackDisplayFromSession(ps)
		}
	}
	if a.db != nil {
		var raw string
		if a.db.QueryRowContext(ctx, `SELECT data FROM playback_live_sessions WHERE id=?`, playID).Scan(&raw) == nil && raw != "" && len(raw) <= 256<<10 {
			var ps core.PlaySession
			if json.Unmarshal([]byte(raw), &ps) == nil {
				return playbackDisplayFromSession(&ps)
			}
		}
		if d := a.clusterPlaybackDisplayFromStats(ctx, playID); d != nil {
			return d
		}
	}
	return nil
}

func playbackDisplayFromSession(ps *core.PlaySession) *clusterplayback.PlaybackDisplay {
	if ps == nil {
		return nil
	}
	var decision core.Decision
	if ps.DeliveryDecision != nil {
		decision = *ps.DeliveryDecision
	} else if ps.Encoder != nil {
		decision = ps.Encoder.Decision
	}
	kind := ps.Decision
	if kind == "" {
		kind = decision.Kind
	}
	videoCopy := ps.DecisionVideoCopy || decision.VideoCopy
	audioCopy := ps.DecisionAudioCopy || decision.AudioCopy
	d := &clusterplayback.PlaybackDisplay{
		Protocol:    string(ps.Client.Protocol),
		Decision:    kind,
		VideoCopy:   videoCopy,
		AudioCopy:   audioCopy,
		Title:       ps.TitleName,
		Viewer:      ps.Username,
		Device:      cmp.Or(ps.Client.DeviceName, ps.Client.Device),
		App:         ps.Client.Product,
		BitrateKbps: decision.BitrateKbps,
	}
	if ps.Key != 0 {
		d.TitleKey = ps.Key.String()
	}
	height := 0
	codec := decision.VideoCodec
	if video := ps.Info.Video(); video != nil {
		height = video.Height
		if videoCopy {
			codec = video.Codec
		} else if decision.MaxHeight > 0 && decision.MaxHeight < height {
			height = decision.MaxHeight
		}
	} else if decision.MaxHeight > 0 {
		height = decision.MaxHeight
	}
	d.Video = videoLabel(codec, height, "")
	return d
}

func (a *App) clusterPlaybackDisplayFromStats(ctx context.Context, playID string) *clusterplayback.PlaybackDisplay {
	var title, username, device, product, protocol, decision string
	var ratingKey int64
	var audioCopy sql.NullInt64
	err := a.db.QueryRowContext(ctx, `SELECT title,username,rating_key,device,product,client_protocol,decision,audio_copy FROM stats_plays WHERE id=?`, playID).
		Scan(&title, &username, &ratingKey, &device, &product, &protocol, &decision, &audioCopy)
	if err != nil {
		return nil
	}
	kind := core.DecisionKind(decision)
	d := &clusterplayback.PlaybackDisplay{
		Protocol:  protocol,
		Decision:  kind,
		VideoCopy: kind == core.DecisionDirectPlay || kind == core.DecisionRemux,
		AudioCopy: kind == core.DecisionDirectPlay || (audioCopy.Valid && audioCopy.Int64 != 0),
		Title:     title,
		Viewer:    username,
		Device:    device,
		App:       product,
	}
	if ratingKey != 0 {
		d.TitleKey = core.RatingKey(ratingKey).String()
	}
	return d
}
