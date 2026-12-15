package plex

import (
	"context"
	"slices"
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/rowtext"
	"github.com/braedonsaunders/ether/internal/frontends/plex/model"
)

const (
	musicVideoExtraType = 4
	concertExtraType    = 9
	plexTypeClip        = "clip"
	typeNumClip         = 12
)

func stampMusicVideo(md *model.Metadata, title *frontend.Title) {
	md.Subtype = "musicVideo"
	extraType := musicVideoExtraType
	if title.MediaRole == "concert" {
		md.Subtype = "concert"
		extraType = concertExtraType
	}
	md.Extra = append(md.Extra, model.A("extraType", extraType))
	md.ParentTitle = title.ParentTitle
	if title.ParentKey != 0 {
		md.ParentRatingKey = title.ParentKey.String()
		md.ParentKey = "/library/metadata/" + md.ParentRatingKey
	}
}

type musicVideoPage struct {
	Items []model.Metadata
	Total int
}

func musicVideosOnly(items []model.Metadata, total int) musicVideoPage {
	count := len(items)
	items = slices.DeleteFunc(items, func(md model.Metadata) bool {
		return md.Type != plexTypeClip || (md.Subtype != "musicVideo" && md.Subtype != "concert")
	})
	return musicVideoPage{Items: items, Total: max(len(items), total-count+len(items))}
}

func (s *Server) artistMusicVideos(ctx context.Context, pr *Request, parent *frontend.Title, offset, limit int, want map[int]bool) musicVideoPage {
	base, ok := s.kindSectionBaseForTitle(ctx, parent)
	if !ok || base != plexBaseArtist || kindTypeForBase(base, string(parent.Type), parent) != plexBaseArtist || limit <= 0 {
		return musicVideoPage{}
	}
	q := frontend.ItemQuery{
		Types: []frontend.MediaType{plexTypeClip}, Offset: offset, Limit: limit, Recursive: true, SuppressExpand: true,
	}
	if len(want) > 0 && !want[musicVideoExtraType] {
		if !want[concertExtraType] {
			return musicVideoPage{}
		}
		q.Role = "concert"
	}
	ctx = frontend.WithoutDirectLookup(s.exp().NoProviderWait(ctx))
	page, err := s.exp().Children(ctx, pr.User, plexDevice(pr), parent.Key, q)
	if err != nil {
		s.log.Debug("artist music videos", "key", parent.Key, "err", err)
		return musicVideoPage{}
	}
	md := s.renderTitles(ctx, pr, page.Items, renderOpts{media: true, storedOnly: true})
	return musicVideosOnly(md, page.Total)
}

func musicVideoTitle(pr *Request) string {
	const title = "Music Videos"
	return rowtext.Label(title).Render(pr.RowLocale, title)
}

func musicVideoHub(pr *Request, id, key string, page musicVideoPage) model.Hub {
	keys := make([]string, 0, len(page.Items))
	for _, md := range page.Items {
		keys = append(keys, md.RatingKey)
	}
	return model.Hub{
		HubIdentifier: id,
		Context:       "hub.music.videos",
		Title:         musicVideoTitle(pr),
		Type:          plexTypeClip,
		Style:         "shelf",
		Key:           key,
		HubKey:        "/library/metadata/" + strings.Join(keys, ","),
		Metadata:      page.Items,
		Size:          len(page.Items),
		TotalSize:     model.Ptr(page.Total),
		More:          page.Total > len(page.Items),
	}
}

func (s *Server) artistMusicVideoHub(ctx context.Context, pr *Request, artist *frontend.Title, count int) model.Hub {
	page := s.artistMusicVideos(ctx, pr, artist, 0, count, nil)
	if len(page.Items) == 0 {
		return model.Hub{}
	}
	return musicVideoHub(pr, "music.videos", "/library/metadata/"+artist.Key.String()+"/extras?extraTypes="+strconv.Itoa(musicVideoExtraType)+","+strconv.Itoa(concertExtraType), page)
}

func (s *Server) sectionMusicVideoHub(ctx context.Context, pr *Request, sec Section, count int) model.Hub {
	if sec.Type != plexBaseArtist || count <= 0 {
		return model.Hub{}
	}
	page, err := s.exp().LibraryItems(ctx, pr.User, plexDevice(pr), sec.IDString(), frontend.ItemQuery{
		Types: []frontend.MediaType{plexTypeClip}, Limit: count, Recursive: true, SuppressExpand: true,
	})
	if err != nil {
		s.log.Debug("section music videos", "section", sec.ID, "err", err)
		return model.Hub{}
	}
	items := musicVideosOnly(s.renderKindSectionItems(ctx, pr, sec, plexTypeClip, "all", nil, page.Items, false), page.Total)
	if len(items.Items) == 0 {
		return model.Hub{}
	}
	hub := musicVideoHub(pr, "music.videos."+sec.IDString(), "/library/sections/"+sec.IDString()+"/all?type="+strconv.Itoa(typeNumClip), items)
	hub.Promoted = model.Ptr(true)
	return hub
}
