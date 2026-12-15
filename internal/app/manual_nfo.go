package app

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/plugins"
	"github.com/braedonsaunders/ether/internal/releaseparse"
)

const manualNFOLimit = 256 << 10

type nfoMetadata struct {
	XMLName       xml.Name
	Title         string   `xml:"title"`
	OriginalTitle string   `xml:"originaltitle"`
	Year          int      `xml:"year"`
	Plot          string   `xml:"plot"`
	Genres        []string `xml:"genre"`
	Rating        string   `xml:"rating"`
	Ratings       []struct {
		Value   string  `xml:"value"`
		Max     float64 `xml:"max,attr"`
		Default bool    `xml:"default,attr"`
	} `xml:"ratings>rating"`
	MPAA      string   `xml:"mpaa"`
	Runtime   int      `xml:"runtime"`
	Studios   []string `xml:"studio"`
	Premiered string   `xml:"premiered"`
	Aired     string   `xml:"aired"`
	Season    int      `xml:"season"`
	Episode   int      `xml:"episode"`
	IDs       []struct {
		Type    string `xml:"type,attr"`
		Text    string `xml:",chardata"`
		Default string `xml:"default,attr"`
	} `xml:"uniqueid"`
	Actors []struct {
		Name string `xml:"name"`
	} `xml:"actor"`
}

func parseManualNFO(r io.Reader) (nfoMetadata, error) {
	data, err := io.ReadAll(io.LimitReader(r, manualNFOLimit+1))
	if err != nil || len(data) > manualNFOLimit {
		return nfoMetadata{}, core.ErrUnsupported
	}
	// encoding/xml never expands external entities. Reject all directives,
	// including a DOCTYPE that declares entities without referencing them.
	d := xml.NewDecoder(bytes.NewReader(data))
	for {
		token, err := d.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nfoMetadata{}, core.ErrUnsupported
		}
		if _, directive := token.(xml.Directive); directive {
			return nfoMetadata{}, core.ErrUnsupported
		}
	}
	var out nfoMetadata
	if err := xml.Unmarshal(data, &out); err != nil || !slices.Contains([]string{"movie", "tvshow", "episodedetails"}, out.XMLName.Local) {
		return nfoMetadata{}, core.ErrUnsupported
	}
	return out, nil
}

func (a *App) openManualSidecarRoot(ctx context.Context, in catalog.ManualSidecarSelection) (*os.Root, string, error) {
	roots, err := a.ManualFolders(ctx)
	if err != nil {
		return nil, "", err
	}
	if in.Path == "" && in.Directory {
		in.Path = "."
	}
	if !filepath.IsLocal(in.Path) || !slices.ContainsFunc(roots, func(g core.ManualFolder) bool {
		return g.Plugin == in.Plugin && g.Root == in.Root
	}) {
		return nil, "", core.ErrNotFound
	}
	fs, err := os.OpenRoot(in.Root)
	if err != nil {
		return nil, "", core.ErrNotFound
	}
	info, err := fs.Stat(in.Path)
	if err != nil || (in.Directory && !info.IsDir()) || (!in.Directory && !info.Mode().IsRegular()) {
		fs.Close()
		return nil, "", core.ErrNotFound
	}
	dir := in.Path
	if !in.Directory {
		dir = filepath.Dir(in.Path)
	}
	return fs, dir, nil
}

func openManualSidecar(fs *os.Root, path string, limit int64) (*os.File, error) {
	f, info, err := plugins.OpenRegularFolderFile(fs, path)
	if err != nil {
		return nil, core.ErrNotFound
	}
	if info.Size() > limit {
		f.Close()
		return nil, core.ErrUnsupported
	}
	return f, nil
}

func (a *App) ImportManualNFO(ctx context.Context, in catalog.ManualSidecarSelection) (catalog.ManualNFO, error) {
	fs, dir, err := a.openManualSidecarRoot(ctx, in)
	if err != nil {
		return catalog.ManualNFO{}, err
	}
	defer fs.Close()
	names := []string{filepath.Join(dir, "tvshow.nfo"), filepath.Join(dir, "movie.nfo")}
	var source *core.ManualTitleSource
	if !in.Directory {
		names = append([]string{strings.TrimSuffix(in.Path, filepath.Ext(in.Path)) + ".nfo"}, names...)
		src := core.ManualTitleSource{Plugin: in.Plugin, Kind: "file", Ref: filepath.Join(in.Root, in.Path)}
		ss := a.streamSources()
		if ss == nil {
			return catalog.ManualNFO{}, core.ErrUnsupported
		}
		resolved, err := ss.NormalizeManualSource(ctx, src)
		if err != nil {
			return catalog.ManualNFO{}, err
		}
		source = &resolved
	}
	var metadata nfoMetadata
	for _, path := range names {
		f, err := openManualSidecar(fs, path, manualNFOLimit)
		if errors.Is(err, core.ErrNotFound) {
			continue
		}
		if err != nil {
			return catalog.ManualNFO{}, err
		}
		metadata, err = parseManualNFO(f)
		f.Close()
		if err != nil {
			return catalog.ManualNFO{}, err
		}
		break
	}
	if metadata.XMLName.Local == "" {
		return catalog.ManualNFO{}, core.ErrNotFound
	}
	result := catalog.ManualNFO{Fields: manualNFOFields(metadata, source)}
	if metadata.XMLName.Local == "episodedetails" {
		name := filepath.Base(in.Path)
		result.Fields.Title = releaseparse.Parse(strings.TrimSuffix(name, filepath.Ext(name))).Title
		f, err := openManualSidecar(fs, filepath.Join(dir, "tvshow.nfo"), manualNFOLimit)
		if err == nil {
			show, err := parseManualNFO(f)
			f.Close()
			if err != nil || show.XMLName.Local != "tvshow" {
				return catalog.ManualNFO{}, core.ErrUnsupported
			}
			seasons := result.Fields.Seasons
			result.Fields = manualNFOFields(show, nil)
			result.Fields.Seasons = seasons
		}
	}
	for _, kind := range []string{"poster", "backdrop"} {
		if f := manualSidecarImage(fs, dir, kind); f != nil {
			f.Close()
			result.Artwork = append(result.Artwork, kind)
		}
	}
	if result.Fields.IDs.TMDB != 0 || result.Fields.IDs.IMDB != "" {
		typ := core.TypeMovie
		if result.Fields.Type == "show" {
			typ = core.TypeShow
		}
		result.Match = a.manualNFOCatalogueMatch(ctx, typ, result.Fields.IDs)
	}
	return result, nil
}

func (a *App) manualNFOCatalogueMatch(ctx context.Context, typ core.MediaType, ids core.IDs) *core.ProviderRef {
	lookups := []struct{ source, id string }{
		{"tmdb", strconv.FormatInt(ids.TMDB, 10)},
		{"imdb", ids.IMDB},
	}
	var result *core.ProviderRef
	var found core.RatingKey
	for _, lookup := range lookups {
		keys, err := a.catalog.KeysByProviderID(ctx, lookup.source, lookup.id, []core.MediaType{typ})
		if err != nil {
			return nil
		}
		for _, key := range keys {
			if key == found {
				continue
			}
			title, err := a.catalog.StoredTitle(ctx, key)
			if err != nil || title.ManualType != "" || title.Adult {
				continue
			}
			if ids.TMDB > 0 && title.IDs.TMDB > 0 && ids.TMDB != title.IDs.TMDB ||
				ids.IMDB != "" && title.IDs.IMDB != "" && ids.IMDB != title.IDs.IMDB {
				continue
			}
			ref := core.ProviderRef{Type: typ}
			if title.IDs.TMDB > 0 {
				ref.Source, ref.ID = core.MetadataTMDB, strconv.FormatInt(title.IDs.TMDB, 10)
			} else if title.IDs.TVDB > 0 {
				ref.Source, ref.ID = core.MetadataTVDB, strconv.FormatInt(title.IDs.TVDB, 10)
			}
			if _, err := a.matchSource(ref.Source, typ); err != nil {
				continue
			}
			if found != 0 {
				return nil
			}
			found, result = key, &ref
		}
	}
	return result
}

func manualNFOFields(n nfoMetadata, source *core.ManualTitleSource) catalog.ManualTitleInput {
	if n.XMLName.Local == "episodedetails" {
		return catalog.ManualTitleInput{Type: "show", Seasons: []catalog.ManualSeasonInput{{
			Number:   n.Season,
			Episodes: []catalog.ManualEpisodeInput{{Title: n.Title, Number: n.Episode, AirDate: n.Aired, Summary: n.Plot, RuntimeMinutes: n.Runtime, Source: source, IDs: nfoIDs(n)}},
		}}}
	}
	out := catalog.ManualTitleInput{Type: "movie", Title: n.Title, OriginalTitle: n.OriginalTitle, Year: n.Year,
		ReleaseDate: n.Premiered, Summary: n.Plot, Genres: n.Genres, ContentRating: n.MPAA, RuntimeMinutes: n.Runtime, Studios: n.Studios, Rating: nfoRating(n)}
	if out.ReleaseDate == "" {
		out.ReleaseDate = n.Aired
	}
	if n.XMLName.Local == "tvshow" {
		out.Type = "show"
	}
	for _, actor := range n.Actors {
		out.Cast = append(out.Cast, actor.Name)
	}
	out.IDs = nfoIDs(n)
	return out
}

func nfoIDs(n nfoMetadata) core.IDs {
	var ids core.IDs
	for _, id := range n.IDs {
		value := strings.TrimSpace(id.Text)
		switch strings.ToLower(id.Type) {
		case "imdb":
			ids.IMDB = value
		case "tmdb":
			ids.TMDB, _ = strconv.ParseInt(value, 10, 64)
		case "tvdb":
			ids.TVDB, _ = strconv.ParseInt(value, 10, 64)
		}
	}
	return ids
}

func nfoRating(n nfoMetadata) float64 {
	raw := n.Rating
	var maxRating float64 = 10
	for _, rating := range n.Ratings {
		if raw == "" || rating.Default {
			raw = rating.Value
			if rating.Max > 0 {
				maxRating = rating.Max
			}
		}
		if rating.Default {
			break
		}
	}
	value, err := strconv.ParseFloat(strings.TrimSpace(raw), 64)
	if err != nil || !(value >= 0 && value <= maxRating) {
		return 0
	}
	return value / maxRating * 10
}

func manualSidecarImage(fs *os.Root, dir, kind string) *os.File {
	var names []string
	switch kind {
	case "poster":
		names = []string{"poster.jpg", "folder.jpg"}
	case "backdrop":
		names = []string{"fanart.jpg"}
	}
	for _, name := range names {
		f, err := openManualSidecar(fs, filepath.Join(dir, name), 15<<20)
		if err == nil {
			return f
		}
	}
	return nil
}

func (a *App) ManualNFOImage(ctx context.Context, in catalog.ManualSidecarSelection, kind string) ([]byte, error) {
	fs, dir, err := a.openManualSidecarRoot(ctx, in)
	if err != nil {
		return nil, err
	}
	defer fs.Close()
	f := manualSidecarImage(fs, dir, kind)
	if f == nil {
		return nil, core.ErrNotFound
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, (15<<20)+1))
	if err != nil || len(data) > 15<<20 {
		return nil, core.ErrUnsupported
	}
	return data, nil
}

func (a *App) PreviewManualEpisodes(ctx context.Context, files []core.ManualTitleSource) ([]catalog.ManualEpisodeProposal, error) {
	ss := a.streamSources()
	if ss == nil || len(files) > 32 {
		return nil, core.ErrUnsupported
	}
	out := make([]catalog.ManualEpisodeProposal, 0, len(files))
	for _, src := range files {
		if src.Kind != "file" {
			return nil, core.ErrUnsupported
		}
		file, err := ss.NormalizeManualSource(ctx, src)
		if err != nil {
			return nil, err
		}
		name := strings.ReplaceAll(file.Ref, `\`, "/")
		name = filepath.Base(name)
		name = strings.TrimSuffix(name, filepath.Ext(name))
		parsed := releaseparse.Parse(name)
		row := catalog.ManualEpisodeProposal{Season: 1, ManualEpisodeInput: catalog.ManualEpisodeInput{Title: name, AirDate: parsed.AirDate, Source: &file}}
		if len(parsed.Seasons) == 1 {
			row.Season = parsed.Seasons[0]
		}
		if len(parsed.Episodes) == 1 {
			row.Number = parsed.Episodes[0]
		}
		if row.Number == 0 && len(parsed.AbsoluteEpisodes) == 1 {
			row.Number = parsed.AbsoluteEpisodes[0]
		}
		out = append(out, row)
	}
	return out, nil
}
