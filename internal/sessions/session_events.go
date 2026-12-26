package sessions

import (
	"cmp"
	"slices"

	"github.com/braedonsaunders/ether/internal/frontend"
)

// sessionEvent provides lifecycle metadata for socket and cluster subscribers.
// Subscribers that need session details fetch a fresh snapshot from the broker.
func sessionEvent(kind string, session frontend.Session, timeline *frontend.Timeline) frontend.Event {
	session.MediaPath = ""
	session.Device.Client = ""
	session.Media = nil
	session.Capabilities = nil
	if timeline != nil && timeline.ThroughputBps != 0 {
		observation := *timeline
		observation.ThroughputBps = 0
		timeline = &observation
	}
	return frontend.Event{Type: kind, ViewerID: session.ViewerID, Item: session.Item, SessionID: session.ID, Session: &session, Timeline: timeline}
}

func activePlaybackEvent(kind string, s *brokerSession, timeline *frontend.Timeline) frontend.Event {
	event := sessionEvent(kind, s.public, timeline)
	if s.public.Protocol == "vela" {
		event.PlaybackID = s.playID
		if s.directLive != nil && event.Session.Channel == "" {
			// Library Live has no guide channel. Carry its public item
			// identity so notification adapters can recognize a live tune.
			event.Session.Channel = cmp.Or(s.directLive.ItemID, s.playID)
		}
	}
	return event
}

func velaPlaybackEvent(event frontend.Event) bool {
	if event.PlaybackID == "" || event.Session == nil || event.Session.Protocol != "vela" {
		return false
	}
	switch event.Type {
	case "SessionStarted", "SessionStopped":
		return true
	case "SessionUpdated":
		return event.Timeline != nil && (event.Timeline.State == "playing" || event.Timeline.State == "paused" || event.Timeline.State == "buffering")
	}
	return false
}

// snapshotEvent gives one subscriber ownership of every mutable payload field.
func snapshotEvent(event frontend.Event) frontend.Event {
	event.RowIDs = slices.Clone(event.RowIDs)
	event.Command = clonePtr(event.Command)
	if event.Session != nil {
		session := cloneSession(*event.Session)
		event.Session = &session
	}
	if event.Timeline != nil {
		timeline := *event.Timeline
		timeline.AudioStreamIndex = clonePtr(timeline.AudioStreamIndex)
		timeline.SubtitleStreamIndex = clonePtr(timeline.SubtitleStreamIndex)
		event.Timeline = &timeline
	}
	return event
}
