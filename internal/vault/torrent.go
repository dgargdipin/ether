package vault

import (
	"net/url"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
)

// TorrentRecord keeps durable torrent identity and file metadata only.
func TorrentRecord(r core.Release, files []TorrentFile, info []byte) PutRequest {
	hash := strings.ToLower(r.InfoHash)
	q := url.Values{"xt": {"urn:btih:" + hash}}
	if u, err := url.Parse(r.MagnetURL); err == nil && u.Scheme == "magnet" {
		for _, tr := range u.Query()["tr"] {
			q.Add("tr", tr)
		}
	}
	magnet := "magnet:?" + q.Encode()
	r.MagnetURL = magnet
	r.InfoHash = hash
	r.NZBURL, r.StreamURL, r.StreamOrigin, r.StreamHeaders = "", "", "", nil
	if strings.Contains(r.GUID, "://") || strings.HasPrefix(r.GUID, "magnet:") {
		r.GUID = "urn:btih:" + hash
	}
	t := &Torrent{InfoHash: hash, Magnet: magnet, Info: info}
	for _, f := range files {
		if f.Path == "" || strings.Contains(f.Path, "://") {
			continue
		}
		if f.Episode == 0 {
			info, episodes := releaseparse.ParseEpisodeMember(f.Path)
			if len(episodes) > 0 {
				f.Episode = episodes[0].Episode
				if len(info.Seasons) == 1 {
					f.Season = episodes[0].Season
				}
			}
		}
		t.Files = append(t.Files, f)
	}
	return PutRequest{Release: r, Torrent: t, Source: r.IndexerID, Private: r.Private}
}
