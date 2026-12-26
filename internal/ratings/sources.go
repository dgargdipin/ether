package ratings

// Source describes a score Ether can show on a poster.
type Source struct {
	ID    string `json:"id"`
	Label string `json:"label"`
	Mark  string `json:"mark"`
}

var posterSources = []struct {
	Source
	catalogue, omdb, mdblist bool
}{
	{Source{"tmdb", "TMDB", "TMDB"}, true, false, true},
	{Source{"imdb", "IMDb", "IMDb"}, false, true, true},
	{Source{"tomatoes", "Rotten Tomatoes critics", "RT"}, false, true, true},
	{Source{"popcorn", "Rotten Tomatoes audience", "RT Audience"}, false, false, true},
	{Source{"metacritic", "Metacritic", "MC"}, false, true, true},
	{Source{"trakt", "Trakt", "Trakt"}, false, false, true},
	{Source{"letterboxd", "Letterboxd", "LB"}, false, false, true},
}

func PosterSources(cfg Settings, catalogue bool) []Source {
	omdb := cfg.Enabled && ((cfg.Provider == "omdb" && cfg.APIKey != "") ||
		(cfg.BackupProvider == "omdb" && cfg.BackupAPIKey != ""))
	mdblist := cfg.Enabled && ((cfg.Provider == "mdblist" && cfg.APIKey != "") ||
		(cfg.BackupProvider == "mdblist" && cfg.BackupAPIKey != ""))
	out := make([]Source, 0, len(posterSources))
	for _, src := range posterSources {
		if (src.catalogue && catalogue) || (omdb && src.omdb) || (mdblist && src.mdblist) {
			out = append(out, src.Source)
		}
	}
	return out
}

func PosterMark(id string) string {
	for _, src := range posterSources {
		if src.ID == id {
			return src.Mark
		}
	}
	return ""
}

func CataloguePosterSource() string {
	for _, src := range posterSources {
		if src.catalogue {
			return src.ID
		}
	}
	return ""
}

// suppliesPosterRating reports whether the backup can fill an explicit
// poster choice. It keeps title refreshes from making a call for unrelated
// sources such as a plugin score.
func suppliesPosterRating(provider, id string) bool {
	for _, src := range posterSources {
		if src.ID == id {
			return (src.omdb && provider == "omdb") || (src.mdblist && provider == "mdblist")
		}
	}
	return false
}
