// Package m3u exports viewer-filtered channels and guide data.
package m3u

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/reqmemo"
	"github.com/braedonsaunders/ether/internal/frontend/kit/route"
	"github.com/braedonsaunders/ether/internal/frontend/kit/xmltv"
)

type Frontend struct{}

func (Frontend) Describe() frontend.Descriptor {
	return frontend.Descriptor{ID: "m3u", Name: "M3U and XMLTV", Version: "1.0", Clients: []string{"Channels DVR", "TiviMate"}, SettingsSchema: frontend.AccountSchema("playlist")}
}
func (Frontend) Mount(_ context.Context, host frontend.Host) (frontend.Instance, error) {
	if host.Identity == nil || host.LiveTV == nil || host.Sessions == nil {
		return nil, errors.New("m3u requires identity, live TV and sessions")
	}
	i := &instance{host: host}
	if err := i.registerRoutes(); err != nil {
		return nil, err
	}
	return i, nil
}

// RegisteredRoutes enumerates the same routes mounted at runtime.
func RegisteredRoutes() ([]route.Route, error) {
	i := &instance{}
	if err := i.registerRoutes(); err != nil {
		return nil, err
	}
	return i.router.Routes(), nil
}

func (i *instance) registerRoutes() error {
	i.router = &route.Router{}
	if err := i.router.Handle(http.MethodGet, "/{credential}/guide.xml", http.HandlerFunc(i.guide)); err != nil {
		return err
	}
	if err := i.router.Handle(http.MethodGet, "/{credential}/playlist.m3u", http.HandlerFunc(i.playlist)); err != nil {
		return err
	}
	for _, method := range []string{http.MethodGet, http.MethodHead} {
		if err := i.router.Handle(method, "/sessions/lineup/{tail...}", http.HandlerFunc(i.serveLazy)); err != nil {
			return err
		}
	}
	if err := i.router.Handle(http.MethodGet, "/image/{secret}", http.HandlerFunc(i.image)); err != nil {
		return err
	}
	return nil
}

type instance struct {
	host   frontend.Host
	router *route.Router
}

func (i *instance) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "private, no-store")
		w.Header().Set("Referrer-Policy", "no-referrer")
		ctx := r.Context()
		if !reqmemo.Active(ctx) {
			ctx = reqmemo.With(ctx)
		}
		if frontend.RequestMemoFrom(ctx) == nil {
			ctx = frontend.WithRequestMemo(ctx)
		}
		r = r.Clone(ctx)
		if strings.HasPrefix(r.URL.Path, "/m3u/") {
			u := *r.URL
			u.Path = strings.TrimPrefix(u.Path, "/m3u")
			r.URL = &u
		}
		i.router.ServeHTTP(w, r)
	})
}
func (*instance) Listeners() []frontend.ListenerSpec {
	return []frontend.ListenerSpec{{Shared: true, PathPrefix: "/m3u"}}
}
func (*instance) Discovery() []frontend.Announcer { return nil }
func (*instance) Status(context.Context) frontend.Status {
	return frontend.Status{TargetVersion: "XMLTV", Conformance: "partial"}
}
func (*instance) Close(context.Context) error { return nil }
func (i *instance) Routes() []route.Route     { return i.router.Routes() }

func (i *instance) guide(w http.ResponseWriter, r *http.Request) {
	credential := r.PathValue("credential")
	viewer, err := i.host.Identity.Resolve(r.Context(), credential)
	if err != nil || viewer == nil {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}
	sum := sha256.Sum256([]byte(credential))
	device := frontend.Device{ID: "m3u-" + hex.EncodeToString(sum[:16]), Client: "M3U", Product: "M3U"}
	if i.host.ClientSeen != nil {
		i.host.ClientSeen(device.ID)
	}
	now := time.Now().UTC()
	query := frontend.LiveGuideQuery{Device: device, From: now.Add(-6 * time.Hour), Until: now.Add(48 * time.Hour), Limit: 10000}
	var channels []frontend.LiveChannel
	var programmes []frontend.LiveProgramme
	imageURL := func(item frontend.RatingKey, channel string, images []frontend.Image) string {
		return i.imageURL(r, credential, device, item, channel, images)
	}
	if exporter, ok := i.host.LiveTV.(frontend.LiveGuideExporter); ok {
		channels, programmes, err = exporter.ExportGuide(r.Context(), viewer, device, query.From, query.Until)
		if err == nil {
			programmes, err = orderExportGuide(channels, programmes, query)
		}
		imageURL = i.exportImageURL(r, credential, viewer.ID, device)
	} else {
		channels, err = i.host.LiveTV.Channels(r.Context(), viewer)
		if err == nil {
			for _, channel := range channels {
				if channel.ID != "" {
					query.Channels = append(query.Channels, channel.ID)
				}
			}
			programmes, err = i.collectGuide(r.Context(), viewer, query)
		}
	}
	if err != nil {
		http.Error(w, "Unavailable", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Content-Type", "application/xml; charset=utf-8")
	_ = xmltv.WriteM3U(w, channels, programmes, imageURL)
}

func (i *instance) exportImageURL(r *http.Request, credential string, viewerID int64, device frontend.Device) func(frontend.RatingKey, string, []frontend.Image) string {
	signer, ok := i.host.ImageGrants.(frontend.GuideArtworkSigner)
	if !ok || i.host.SurfaceURL == nil {
		return func(frontend.RatingKey, string, []frontend.Image) string { return "" }
	}
	base, err := i.host.SurfaceURL(r.Context(), r)
	if err != nil {
		return func(frontend.RatingKey, string, []frontend.Image) string { return "" }
	}
	sign, err := signer.PrepareGuideArtwork(r.Context(), credential, viewerID)
	if err != nil {
		return func(frontend.RatingKey, string, []frontend.Image) string { return "" }
	}
	prefix := strings.TrimRight(base, "/") + "/image/"
	return func(item frontend.RatingKey, channel string, images []frontend.Image) string {
		if len(images) == 0 {
			return ""
		}
		secret, err := sign(frontend.ImageGrantRequest{Device: device, Item: item, Channel: channel, Image: images[0]})
		if err != nil {
			return ""
		}
		return prefix + secret
	}
}

// orderExportGuide preserves the order of the old capped channel and time
// splits. Partition indexes into the authorized rows without rereading SQL.
func orderExportGuide(channels []frontend.LiveChannel, rows []frontend.LiveProgramme, q frontend.LiveGuideQuery) ([]frontend.LiveProgramme, error) {
	positions := make(map[string]int, len(channels))
	for _, channel := range channels {
		if channel.ID != "" {
			positions[channel.ID] = len(positions)
		}
	}
	indexes := make([]int, 0, len(rows))
	for k := range rows {
		if _, allowed := positions[rows[k].ChannelID]; allowed {
			indexes = append(indexes, k)
		}
	}
	position := func(index int) int { return positions[rows[index].ChannelID] }
	result := make([]frontend.LiveProgramme, 0, len(rows))
	seen := make(map[guideProgrammeKey]bool, len(rows))
	var collect func([]int, int, int, time.Time, time.Time) error
	collect = func(indices []int, first, last int, from, until time.Time) error {
		if len(indices) < q.Limit {
			for _, index := range indices {
				p := rows[index]
				if key := programmeKey(p); !seen[key] {
					seen[key] = true
					result = append(result, p)
				}
			}
			return nil
		}
		var left, right []int
		if last-first > 1 {
			middle := first + (last-first)/2
			for _, index := range indices {
				if position(index) < middle {
					left = append(left, index)
				} else {
					right = append(right, index)
				}
			}
			if err := collect(left, first, middle, from, until); err != nil {
				return err
			}
			return collect(right, middle, last, from, until)
		}
		if until.Sub(from) <= time.Second {
			return errors.New("guide result exceeds capacity")
		}
		middle := from.Add(until.Sub(from) / 2)
		for _, index := range indices {
			p := rows[index]
			if p.Start.Before(middle) {
				left = append(left, index)
			}
			if p.End.After(middle) {
				right = append(right, index)
			}
		}
		if err := collect(left, first, last, from, middle); err != nil {
			return err
		}
		return collect(right, first, last, middle, until)
	}
	err := collect(indexes, 0, len(positions), q.From, q.Until)
	return result, err
}

type guideProgrammeKey struct {
	channel, id, title string
	start, end         int64
}

func programmeKey(p frontend.LiveProgramme) guideProgrammeKey {
	return guideProgrammeKey{p.ChannelID, p.ID, p.Title, p.Start.UnixNano(), p.End.UnixNano()}
}

// collectGuide divides capped responses until each subquery is complete. A
// programme crossing a time split is returned only once.
func (i *instance) collectGuide(ctx context.Context, viewer *frontend.Viewer, query frontend.LiveGuideQuery) ([]frontend.LiveProgramme, error) {
	if len(query.Channels) == 0 {
		return nil, nil
	}
	seen := make(map[guideProgrammeKey]bool)
	var result []frontend.LiveProgramme
	var collect func(frontend.LiveGuideQuery) error
	collect = func(q frontend.LiveGuideQuery) error {
		page, err := i.host.LiveTV.Guide(ctx, viewer, q)
		if err != nil {
			return err
		}
		if len(page) >= q.Limit {
			left, right := q, q
			if len(q.Channels) > 1 {
				middle := len(q.Channels) / 2
				left.Channels, right.Channels = q.Channels[:middle], q.Channels[middle:]
			} else {
				if q.Until.Sub(q.From) <= time.Second {
					return errors.New("guide result exceeds capacity")
				}
				middle := q.From.Add(q.Until.Sub(q.From) / 2)
				left.Until, right.From = middle, middle
			}
			if err := collect(left); err != nil {
				return err
			}
			return collect(right)
		}
		for _, p := range page {
			key := programmeKey(p)
			if !seen[key] {
				seen[key] = true
				result = append(result, p)
			}
		}
		return nil
	}
	if err := collect(query); err != nil {
		return nil, err
	}
	return result, nil
}

func (i *instance) image(w http.ResponseWriter, r *http.Request) {
	if i.host.ImageGrants == nil {
		http.NotFound(w, r)
		return
	}
	i.host.ImageGrants.Serve(w, r, r.PathValue("secret"))
}

func (i *instance) imageURL(r *http.Request, credential string, device frontend.Device, item frontend.RatingKey, channel string, images []frontend.Image) string {
	if i.host.ImageGrants == nil || i.host.SurfaceURL == nil || len(images) == 0 {
		return ""
	}
	base, err := i.host.SurfaceURL(r.Context(), r)
	if err != nil {
		return ""
	}
	secret, err := i.host.ImageGrants.Issue(r.Context(), frontend.ImageGrantRequest{Credential: credential, Device: device, Item: item, Channel: channel, Image: images[0]})
	if err != nil {
		return ""
	}
	return strings.TrimRight(base, "/") + "/image/" + secret
}
