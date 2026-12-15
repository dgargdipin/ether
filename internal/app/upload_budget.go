package app

import (
	"context"
	"net"
	"net/netip"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/egress"
	"github.com/braedonsaunders/ether/internal/playback"
	"github.com/braedonsaunders/ether/internal/plexguid"
	"github.com/braedonsaunders/ether/internal/transcode"
	"github.com/braedonsaunders/ether/internal/uploadbudget"
)

func (a *App) buildUploadBudget() {
	if a == nil || a.uploadBudget != nil {
		return
	}
	clientID := ""
	if a.cfg != nil {
		cfg := a.cfg.Read()
		clientID = plexguid.ClientIdentifier(cfg.Plex.ClientIdentifier, cfg.Server.MachineIdentifier)
	}
	poller := uploadbudget.NewPMSPoller(uploadbudget.PMSPollerOptions{
		HTTP:     egress.Client(egress.CapDirect, 4*time.Second),
		ClientID: clientID,
		Now:      parityClock(),
		LinkedPMS: func(ctx context.Context) ([]uploadbudget.ServerTarget, error) {
			if a.plexServers == nil {
				return nil, nil
			}
			servers, err := a.plexServers.LinkedServers(ctx)
			if err != nil {
				return nil, err
			}
			out := make([]uploadbudget.ServerTarget, 0, len(servers))
			selfID := ""
			if a.cfg != nil {
				selfID = a.cfg.Read().Server.MachineIdentifier
			}
			for _, srv := range servers {
				if srv.MachineID == selfID {
					continue
				}
				out = append(out, uploadbudget.ServerTarget{
					MachineID:    srv.MachineID,
					Name:         srv.Name,
					BaseURL:      srv.BaseURL,
					Token:        srv.Token,
					SharesUplink: srv.SharesUplink,
				})
			}
			return out, nil
		},
	})

	a.uploadBudget = uploadbudget.NewManager(uploadbudget.Options{
		Logger: a.log.With("component", "upload-budget"),
		Now:    parityClock(),
		OverrideKbps: func() int {
			if a.cfg == nil {
				return 0
			}
			return a.cfg.Read().Transcode.RemoteUploadBudgetKbps
		},
		VideoTranscodingOff: func() bool {
			if a.cfg == nil {
				return false
			}
			return a.cfg.Read().Transcode.VideoTranscodingOff()
		},
		ActiveSessions: func() []*core.PlaySession {
			sessions := (ownerPlayback{Playback: a.playback, app: a}).localSessions()
			kept := sessions[:0]
			for _, ps := range sessions {
				if !liveProgrammeSource(ps) {
					kept = append(kept, ps)
				}
			}
			return kept
		},
		AdaptiveTarget: func(sessionID string) uploadbudget.AdaptiveTarget {
			encoder, ok := a.transcodeSessionForPlay(sessionID).(*transcode.Session)
			if !ok {
				return uploadbudget.AdaptiveTarget{}
			}
			rungs, cap, clamp, adaptive := encoder.BudgetRateOptions()
			if !adaptive {
				return uploadbudget.AdaptiveTarget{ID: encoder.ID()}
			}
			return uploadbudget.AdaptiveTarget{
				ID: encoder.ID(), Encoder: encoder, RungsKbps: rungs, CurrentCap: cap, ClampFloorGap: clamp,
				Apply: func(cap, floor int) (bool, string) {
					if a.transcodeSessionForPlay(sessionID) != encoder {
						return false, ""
					}
					applied, rungID := encoder.SetBudgetCapWithFloor(cap, floor)
					if applied {
						a.notifySessionsChanged()
					}
					return applied, rungID
				},
			}
		},
		Poller: poller,
	})

	if a.transcoder != nil {
		a.transcoder.SetRemoteDeliveryObserver(a.observeTranscodeRemoteDelivery)
	}
	if a.playback != nil {
		a.playback.SetRemoteDeliveryObserver(a.observeDirectRemoteDelivery)
	}
}

func (a *App) transcodeSessionIDForPlay(playID string) string {
	if encoder := a.transcodeSessionForPlay(playID); encoder != nil {
		return encoder.ID()
	}
	return ""
}

func (a *App) transcodeSessionForPlay(playID string) core.HLSSession {
	if a == nil || playID == "" {
		return nil
	}
	if a.frontends != nil && a.frontends.broker != nil {
		if hs, ok := a.frontends.broker.TranscodeFor(context.Background(), playID); ok && hs != nil && hs.ID() != "" {
			return hs
		}
	}
	if a.transcoder != nil {
		if hs, ok := a.transcoder.Session(playID); ok {
			return hs
		}
	}
	return nil
}

func (a *App) observeTranscodeRemoteDelivery(ev transcode.RemoteDeliveryEvent) {
	if a == nil || a.uploadBudget == nil {
		return
	}
	// Resolve the owning PlaySession to honour trusted-proxy / WAN locality
	// and strictly exclude LAN streams from the WAN upload capacity estimator.
	var matched *core.PlaySession
	for _, ps := range (ownerPlayback{Playback: a.playback, app: a}).localSessions() {
		if ps == nil {
			continue
		}
		if ps.ID == ev.SessionID || a.transcodeSessionIDForPlay(ps.ID) == ev.SessionID {
			matched = ps
			break
		}
	}
	sessionID := ev.SessionID
	starved := false
	if matched != nil {
		if !matched.Client.Remote {
			return // LAN stream: never feed WAN upload capacity estimator.
		}
		sessionID = matched.ID
		if core.SessionActiveStream(matched) && !matched.Client.NoPlaybackTelemetry && matched.Experience != nil && matched.Experience.BufferEvents > 0 {
			starved = a.uploadBudget.NoteBufferEvents(sessionID, matched.Experience.BufferEvents)
		}
	} else {
		host, _, err := net.SplitHostPort(ev.RemoteAddr)
		if err != nil {
			return
		}
		ip, err := netip.ParseAddr(host)
		if err != nil || a.playbackLAN(ip) {
			return
		}
	}
	a.uploadBudget.ObserveDelivery(sessionID, uploadbudget.Observation{
		Bytes:            ev.Bytes,
		Duration:         ev.Duration,
		SegDuration:      ev.SegDuration,
		MediaBitrateKbps: ev.MediaBitrateKbps,
		TCPBacklogBytes:  ev.TCPBacklogBytes,
		TCPStall:         ev.TCPStall,
		BufferFilling:    ev.BufferFilling,
		Starved:          starved,
	})
}

func (a *App) observeDirectRemoteDelivery(ev playback.RemoteDeliveryEvent) {
	if a == nil || a.uploadBudget == nil {
		return
	}
	a.uploadBudget.ObserveDelivery(ev.SessionID, uploadbudget.Observation{
		Bytes:            ev.Bytes,
		Duration:         ev.Duration,
		MediaBitrateKbps: ev.MediaBitrateKbps,
		TCPBacklogBytes:  ev.TCPBacklogBytes,
		TCPStall:         ev.TCPStall,
		BufferFilling:    ev.BufferFilling,
		Starved:          ev.Starved,
	})
}

func (a *App) remoteUploadCap(ctx context.Context, sessionID string, caps core.ClientCaps, allowTranscoding bool, existingCapKbps int, demandKbps int) (int, bool) {
	if a == nil || a.uploadBudget == nil {
		return existingCapKbps, false
	}
	return a.uploadBudget.RemoteCapForNewStream(ctx, sessionID, caps, allowTranscoding, existingCapKbps, demandKbps)
}

func (a *App) recordUploadCap(sessionID string, capKbps int, fromBudget bool) {
	if a == nil || a.uploadBudget == nil {
		return
	}
	a.uploadBudget.RecordSessionCap(sessionID, capKbps, fromBudget)
}

func (a *App) uploadBudgetStatus(context.Context) any {
	if a == nil || a.uploadBudget == nil {
		return uploadbudget.StatusSnapshot{Source: "learning"}
	}
	return a.uploadBudget.Status()
}

func (a *App) sessionBudgetCapInfo(p *core.PlaySession) (capKbps int, source string) {
	if a == nil || p == nil || !p.Client.Remote {
		return 0, ""
	}
	txID := a.transcodeSessionIDForPlay(p.ID)
	if txID != "" && a.transcoder != nil {
		if cap, active, _ := a.transcoder.SessionBudgetStatus(txID); active && cap > 0 {
			return cap, uploadbudget.CapSourceUploadBudget
		}
	}
	if cap := a.uploadBudget.EffectiveAdmissionCap(p, txID); cap > 0 {
		return cap, uploadbudget.CapSourceUploadBudget
	}
	return 0, ""
}

func (a *App) invalidateUploadLinks() {
	if a != nil && a.uploadBudget != nil {
		a.uploadBudget.InvalidateLinkedPMS()
	}
}
