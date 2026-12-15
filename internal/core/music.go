package core

import "strings"

// MusicTrack is the hierarchy and cover selection for one recording.
type MusicTrack struct {
	Album, Artist  TitleParent
	Disc, Position int
	CoverOwner     RatingKey
}

func (t Title) MusicTrack() (MusicTrack, bool) {
	if t.MediaRole != MediaRoleTrack && t.MBItemType != "Audio" &&
		!(t.MediaClass == MediaClassMusic && t.Type == TypeEpisode && t.MediaRole == "") {
		return MusicTrack{}, false
	}
	track := MusicTrack{Disc: t.Disc, Position: t.ItemIndex}
	if track.Position <= 0 {
		track.Position = t.Episode
	}
	if track.Disc <= 0 && track.Position > 0 {
		track.Disc = 1
	}
	for _, parent := range t.MediaParents {
		switch parent.Role {
		case MediaRoleAlbum:
			if track.Album.Key == 0 {
				track.Album = parent
			}
		case MediaRoleArtist:
			if track.Artist.Key == 0 {
				track.Artist = parent
			}
		}
	}
	// Older projections and flat album children carry only the generic keys.
	if track.Album.Key == 0 && t.ParentKey != 0 && t.ParentKey != track.Artist.Key {
		track.Album = TitleParent{Key: t.ParentKey, Title: t.ParentTitle, Role: MediaRoleAlbum}
	}
	if track.Artist.Key == 0 && t.ShowKey != 0 && t.ShowKey != track.Album.Key {
		track.Artist = TitleParent{Key: t.ShowKey, Title: t.ShowTitle, Role: MediaRoleArtist}
	}
	if t.PosterPath != "" || t.StillPath != "" {
		track.CoverOwner = t.Key
	} else if track.Album.Key != 0 {
		track.CoverOwner = track.Album.Key
	}
	return track, true
}

// MusicArtists resolves performers and album artists independently. Legacy
// untyped credits are used only when the corresponding explicit role is absent.
func (t Title) MusicArtists() (performers, albumArtists []MediaCredit) {
	var legacy, parents []MediaCredit
	add := func(c MediaCredit) {
		switch strings.ToLower(strings.TrimSpace(c.Role)) {
		case "artist", "artists", "performer", "performers":
			performers = append(performers, c)
		case "albumartist", "albumartists", "album_artist", "album_artists", "album artist":
			albumArtists = append(albumArtists, c)
		case "":
			legacy = append(legacy, c)
		}
	}
	for _, c := range t.MediaCredits {
		add(c)
	}
	for _, p := range t.Cast {
		add(MediaCredit{Name: p.Name, Role: p.Role, PersonID: p.ID, TMDB: p.TMDB})
	}
	for _, p := range t.MediaParents {
		if p.Role == MediaRoleArtist {
			parents = append(parents, MediaCredit{Name: p.Title, PersonID: p.FacetID})
		}
	}
	if len(performers) == 0 {
		performers = append(legacy, parents...)
		if len(performers) == 0 {
			performers = albumArtists
		}
	}
	if len(albumArtists) == 0 {
		albumArtists = parents
		if len(albumArtists) == 0 {
			albumArtists = performers
		}
	}
	return performers, albumArtists
}
