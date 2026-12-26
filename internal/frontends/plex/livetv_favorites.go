package plex

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
)

// Plex clients save guide stars to Plex's account service using PUT. Read
// that account list off the request path and import this server's entries.
func (s *Server) refreshLiveFavorites(r *http.Request) {
	pr := FromContext(r.Context())
	receipt, ok := acceptanceFrom(r.Context())
	if !ok || !receipt.PlexCredential() || pr == nil || pr.User == nil || pr.User.PlexID <= 0 || pr.Token == "" || !s.liveTVEnabled() {
		return
	}
	service, ok := s.svc().liveTV.(frontend.ChannelFavorites)
	if !ok {
		return
	}
	u, token := *pr.User, pr.Token
	source := "server://" + s.identity().MachineIdentifier + "/" + frontend.LiveTVProvider
	if last, ok := s.liveFavoriteRefresh.Load(u.ID); ok && time.Since(last.(time.Time)) < time.Minute {
		return
	}
	s.liveFavoriteJobs.submit(strconv.FormatInt(u.ID, 10), func(ctx context.Context) {
		s.liveFavoriteRefresh.Store(u.ID, time.Now())
		s.liveFavoriteRefresh.Range(func(key, value any) bool {
			if time.Since(value.(time.Time)) > 10*time.Minute {
				s.liveFavoriteRefresh.CompareAndDelete(key, value)
			}
			return true
		})
		ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
		defer cancel()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://epg.provider.plex.tv/settings/favoriteChannels", nil)
		if err != nil {
			return
		}
		req.Header.Set("Accept", "application/json")
		req.Header.Set("X-Plex-Token", token)
		req.Header.Set("X-Plex-Provider-Version", "5.1")
		client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
		resp, err := client.Do(req)
		if err != nil {
			return
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return
		}
		var body struct {
			MediaContainer *struct {
				FavoriteChannel []struct {
					Source string `json:"source"`
					ID     string `json:"id"`
					Key    string `json:"key"`
				} `json:"FavoriteChannel"`
			} `json:"MediaContainer"`
		}
		decoder := json.NewDecoder(io.LimitReader(resp.Body, 2<<20))
		if decoder.Decode(&body) != nil || body.MediaContainer == nil {
			return
		}
		var ids []string
		for _, ch := range body.MediaContainer.FavoriteChannel {
			if !strings.EqualFold(ch.Source, source) {
				continue
			}
			id := ch.ID
			if id == "" {
				id = ch.Key
			}
			if id != "" && len(id) <= 128 {
				ids = append(ids, id)
			}
		}
		if identity := s.getHost().Identity; identity == nil || identity.ReceiptCurrent(ctx, receipt) != nil {
			return
		}
		if err := service.SyncChannelFavorites(ctx, &u, ids); err != nil && ctx.Err() == nil {
			s.log.Warn("sync Plex guide favourites", "error", err)
		}
	})
}
