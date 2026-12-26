package app

import (
	"context"
	"crypto/rand"
	"errors"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/sessions"
)

// Player messages: owner Activity's Message action on one stream. The text
// shows on the player (Jellyfin and Emby DisplayMessage, Silo
// display_message, a Vela in-app alert). "Stop with this message" stops the
// stream with the text as the reason, which Plex apps show too.

// stopMessageDelay lets a player leave its playback screen before a stop's
// reason arrives. Jellyfin Web closes an open dialog when playback stops
// (its way back out of the player), so a message sent first is never seen
// and the player stays on a black screen. Vela is the exception: it gets
// the reason just before the stop, so its ended event carries it.
const stopMessageDelay = 1500 * time.Millisecond

// stopThenMessage runs stop, then shows text, kept up until dismissed, on
// the sessions that were playing playID. It returns stop's error.
func (a *App) stopThenMessage(ctx context.Context, playID string, viewerID, actorID int64, text, kind string, stop func() error) error {
	text = strings.TrimSpace(text)
	var targets []frontend.Session
	if a != nil && a.frontends != nil && a.frontends.broker != nil {
		targets = a.frontends.broker.PlaybackSessions(playID)
	}
	var vela, later []frontend.Session
	for _, s := range targets {
		if s.Protocol == "vela" {
			vela = append(vela, s)
		} else {
			later = append(later, s)
		}
	}
	if text != "" && len(vela) > 0 {
		a.frontends.broker.MessageSessions(ctx, vela, actorID, text, true)
		a.alertViewer(viewerID, kind, text)
	}
	err := stop()
	if err != nil || text == "" || len(later) == 0 {
		return err
	}
	time.AfterFunc(stopMessageDelay, func() {
		a.frontends.broker.MessageSessions(context.WithoutCancel(ctx), later, actorID, text, true)
	})
	return err
}

// messagePlayback shows text on one stream (a playback ID from owner
// Activity): a DisplayMessage in Jellyfin and Emby, a display_message in
// Silo, and an in-app alert in Vela. Plex apps cannot show it. actorID is
// the owner sending it, 0 for the server. sticky keeps it up until dismissed
// (a stop's reason); otherwise Jellyfin and Emby show a brief toast. It
// returns the streams reached.
func (a *App) messagePlayback(ctx context.Context, playID string, viewerID, actorID int64, text, kind string, sticky bool) []frontend.Session {
	text = strings.TrimSpace(text)
	if a == nil || text == "" || a.frontends == nil || a.frontends.broker == nil {
		return nil
	}
	reached := a.frontends.broker.MessagePlaybackSticky(ctx, playID, actorID, text, sticky)
	for _, s := range reached {
		if s.Protocol == "vela" {
			a.alertViewer(viewerID, kind, text)
			break
		}
	}
	return reached
}

// Vela's plain toast shows one title line and two body lines.
const viewerAlertBody = 160

// alertViewer sends a viewer-scoped in-app alert: Vela 0.2.62 and later
// show it as a plain toast over any page and in the player. It carries no
// live event, so no plugin surface draws it and spoiler-free viewers get
// it too.
func (a *App) alertViewer(viewerID int64, kind, text string) bool {
	if a == nil || a.liveEvents == nil || viewerID <= 0 {
		return false
	}
	text = alertBody(text)
	if text == "" {
		return false
	}
	title := "Ether"
	if a.cfg != nil {
		if name := strings.TrimSpace(a.cfg.Read().Server.FriendlyName); name != "" {
			title = name
		}
	}
	alert := core.LiveEventAlert{ID: kind + ":" + rand.Text(), Kind: kind, Title: title, Body: text, At: time.Now().UTC().Format(time.RFC3339)}
	return a.liveEvents.AlertDeliverer().PublishAlert(viewerID, alert) > 0
}

// alertBody fits text to a plain toast: one line, at most viewerAlertBody
// characters, cut with an ellipsis.
func alertBody(text string) string {
	text = strings.Join(strings.Fields(text), " ")
	if utf8.RuneCountInString(text) > viewerAlertBody {
		runes := []rune(text)
		text = strings.TrimSpace(string(runes[:viewerAlertBody-1])) + "…"
	}
	return text
}

// streamMessageResult says where a console message went.
type streamMessageResult struct {
	// Streams counts the streams addressed, Shown those whose app shows a
	// message (Jellyfin, Emby, Silo, Vela) and Plex those that cannot.
	Streams int  `json:"streams"`
	Shown   int  `json:"shown"`
	Plex    int  `json:"plex"`
	Stopped int  `json:"stopped"`
	Found   bool `json:"found"`
}

func validStreamMessage(text string) (string, bool) {
	text = strings.TrimSpace(text)
	return text, text != "" && len(text) <= sessions.MaxSessionMessage && utf8.ValidString(text)
}

// sendStreamMessage messages (and with stop, stops) one stream from owner
// Activity. A stop hands the text to Plex as the termination reason.
func (a *App) sendStreamMessage(ctx context.Context, actorID int64, s *core.PlaySession, text string, stop bool) streamMessageResult {
	out := streamMessageResult{Streams: 1, Found: true}
	var reached []frontend.Session
	if stop {
		// Stop first: Jellyfin Web would close a message shown before it.
		if a.frontends != nil && a.frontends.broker != nil {
			reached = a.frontends.broker.PlaybackSessions(s.ID)
		}
		if err := a.stopThenMessage(ctx, s.ID, s.UserID, actorID, text, "message", func() error {
			return a.stopOwnerSessionWithReason(ctx, s.ID, text)
		}); err == nil {
			out.Stopped = 1
		}
	} else {
		reached = a.messagePlayback(ctx, s.ID, s.UserID, actorID, text, "message", false)
	}
	plex := string(s.Client.Protocol) == "plex"
	shown := false
	for _, r := range reached {
		switch r.Protocol {
		case "plex":
			plex = true
		case "jellyfin", "emby", "silo", "vela":
			shown = true
		}
	}
	if plex {
		out.Plex = 1
	}
	if shown {
		out.Shown = 1
	}
	return out
}

// consoleMessageSession is owner Activity's Message action on one stream.
func (a *App) consoleMessageSession(ctx context.Context, id, message string, stop bool) (any, bool, error) {
	text, valid := validStreamMessage(message)
	if !valid {
		return nil, false, errors.New("write a message of 1 to 4096 characters")
	}
	s, ok := (ownerPlayback{Playback: a.playback, app: a}).Session(ctx, id)
	if !ok || s == nil {
		return streamMessageResult{}, false, nil
	}
	return a.sendStreamMessage(ctx, a.consoleActorID(ctx), s, text, stop), true, nil
}

func (a *App) consoleActorID(ctx context.Context) int64 {
	if a.users == nil {
		return 0
	}
	if owner, err := a.users.Owner(ctx); err == nil && owner != nil {
		return owner.ID
	}
	return 0
}

// messageViewer messages every stream of one viewer.
func (a *App) messageViewer(ctx context.Context, actorID, viewerID int64, text string, stop bool) streamMessageResult {
	out := streamMessageResult{Found: true}
	for _, s := range (ownerPlayback{Playback: a.playback, app: a}).Sessions(ctx) {
		if s == nil || s.UserID != viewerID {
			continue
		}
		r := a.sendStreamMessage(ctx, actorID, s, text, stop)
		out.Streams += r.Streams
		out.Shown += r.Shown
		out.Plex += r.Plex
		out.Stopped += r.Stopped
	}
	return out
}
