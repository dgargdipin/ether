package livetv

import (
	"context"
	"slices"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
)

type channelPINKey struct{}

type channelPINGrant struct {
	channel      string
	title        string
	wholeChannel bool
}

func lockedProgramme(c Channel, p *Programme) string {
	if p == nil {
		return ""
	}
	title := strings.ToLower(strings.TrimSpace(p.Item.Title))
	for _, selected := range []string{title, strings.ToLower(strings.TrimSpace(p.Item.ShowTitle))} {
		if selected != "" && slices.ContainsFunc(c.PINLockedTitles, func(title string) bool { return strings.EqualFold(title, selected) }) {
			return selected
		}
	}
	return ""
}

func channelPINAllows(ctx context.Context, c Channel, p *Programme) bool {
	grant, _ := ctx.Value(channelPINKey{}).(channelPINGrant)
	if c.PINLocked && (grant.channel != c.ID || !grant.wholeChannel) {
		return false
	}
	title := lockedProgramme(c, p)
	return title == "" || grant.channel == c.ID && (grant.wholeChannel || grant.title == title)
}

func (s *Service) authorizeChannelPIN(ctx context.Context, c Channel, p *Programme, u *core.User) (channelPINGrant, error) {
	title := lockedProgramme(c, p)
	if !c.PINLocked && title == "" {
		return channelPINGrant{}, nil
	}
	if s.o.CheckProfilePIN == nil {
		return channelPINGrant{}, core.ErrLivePINRequired
	}
	if err := s.o.CheckProfilePIN(ctx, u.ID, core.RequestedLivePIN(ctx)); err != nil {
		return channelPINGrant{}, err
	}
	return channelPINGrant{channel: c.ID, title: title, wholeChannel: c.PINLocked}, nil
}

// Preserve the PIN grant of the existing session when checking media access.
// A grant on a title only covers that title, including across a schedule change.
func (s *Service) AllowedSessionChannelCached(ctx context.Context, u *core.User, id, sessionID string, cached func(context.Context, core.RatingKey) (*core.Title, error)) error {
	s.mu.Lock()
	session := s.sessions[sessionID]
	s.mu.Unlock()
	if session != nil && u != nil && session.info.UserID == u.ID {
		ctx = context.WithValue(ctx, channelPINKey{}, session.channelPIN)
	}
	return s.AllowedChannelCached(ctx, u, id, cached)
}

type pinChannelListKey struct{}

// VelaChannels lists locked channels as name-and-number only so Vela can
// initiate a PIN challenge. Guide and media lookups still enforce the lock.
func (s *Service) VelaChannels(ctx context.Context, u *core.User, ids []string) ([]Channel, error) {
	return s.allowedChannels(context.WithValue(ctx, pinChannelListKey{}, true), u, ids, false)
}
