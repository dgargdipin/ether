package dvr

import "time"

// RecordingName is the guide identity shared by recording files and libraries.
type RecordingName struct {
	Movie        bool
	Title        string
	Year         int
	Season       int
	Episode      int
	EpisodeTitle string
	AiredAt      time.Time
}

// NameRecording classifies an airing and chooses its display and grouping fields.
func NameRecording(p Programme) RecordingName {
	at := p.Start.Local()
	name := RecordingName{Movie: p.IsMovie(), AiredAt: at}
	if name.Movie {
		name.Title, name.Year = p.Title, p.Year()
		return name
	}
	name.Title, name.Year = p.Show(), at.Year()
	name.Season, name.Episode, name.EpisodeTitle = max(p.Season, 0), p.Episode, p.EpisodeTitle
	if name.Episode <= 0 && name.Season == 0 {
		name.Season = name.Year
	}
	if name.Title == "" {
		name.Title = "Recording"
	}
	return name
}

// DisplayEpisode uses the airing date when the guide has no episode title.
func (n RecordingName) DisplayEpisode() string {
	if n.EpisodeTitle != "" {
		return n.EpisodeTitle
	}
	return n.Title + " " + n.AiredAt.Format("2006-01-02 15:04")
}
