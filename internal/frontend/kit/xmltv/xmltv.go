// Package xmltv streams the wire formats used by the IPTV guide exports.
package xmltv

import (
	"encoding/xml"
	"fmt"
	"io"
	"slices"
	"strconv"

	"github.com/braedonsaunders/ether/internal/frontend"
)

const timeFormat = "20060102150405 -0700"

var root = xml.StartElement{Name: xml.Name{Local: "tv"}}

func begin(w io.Writer) (*xml.Encoder, error) {
	if _, err := io.WriteString(w, xml.Header); err != nil {
		return nil, err
	}
	e := xml.NewEncoder(w)
	return e, e.EncodeToken(root)
}

func finish(e *xml.Encoder) error {
	if err := e.EncodeToken(root.End()); err != nil {
		return err
	}
	return e.Flush()
}

type xmlChannel struct {
	ID   string   `xml:"id,attr"`
	Name string   `xml:"display-name"`
	Icon *xmlIcon `xml:"icon,omitempty"`
}
type xmlIcon struct {
	Src string `xml:"src,attr"`
}
type xmlEpisode struct {
	System string `xml:"system,attr"`
	Value  string `xml:",chardata"`
}
type xmlRating struct {
	Value string `xml:"value"`
}
type xmlProgramme struct {
	Title       string      `xml:"title"`
	Description *string     `xml:"desc,omitempty"`
	Episode     string      `xml:"sub-title,omitempty"`
	Number      *xmlEpisode `xml:"episode-num,omitempty"`
	Rating      *xmlRating  `xml:"rating,omitempty"`
	Icon        *xmlIcon    `xml:"icon,omitempty"`
}

// EpisodeNumber formats a known episode as xmltv_ns, with an empty season
// component when the season is unknown.
func EpisodeNumber(season, episode int) string {
	if episode <= 0 {
		return ""
	}
	prefix := ""
	if season > 0 {
		prefix = strconv.Itoa(season - 1)
	}
	return fmt.Sprintf("%s.%d.", prefix, episode-1)
}

func programme(p frontend.LiveProgramme, alwaysDescribe bool) xmlProgramme {
	row := xmlProgramme{Title: p.Title, Episode: p.EpisodeTitle}
	if p.Rating != "" {
		row.Rating = &xmlRating{Value: p.Rating}
	}
	if alwaysDescribe || p.Summary != "" {
		description := p.Summary
		row.Description = &description
	}
	if number := EpisodeNumber(p.Season, p.Episode); number != "" {
		row.Number = &xmlEpisode{System: "xmltv_ns", Value: number}
	}
	return row
}

// WriteM3U encodes the M3U guide in the supplied programme order.
func WriteM3U(w io.Writer, channels []frontend.LiveChannel, programmes []frontend.LiveProgramme, imageURL func(frontend.RatingKey, string, []frontend.Image) string) error {
	e, err := begin(w)
	if err != nil {
		return err
	}
	allowed := make(map[string]bool, len(channels))
	for _, channel := range channels {
		if channel.ID == "" {
			continue
		}
		allowed[channel.ID] = true
		item := xmlChannel{ID: channel.ID, Name: channel.Name}
		if src := imageURL(0, channel.ID, channel.Images); src != "" {
			item.Icon = &xmlIcon{Src: src}
		}
		if err := e.EncodeElement(item, xml.StartElement{Name: xml.Name{Local: "channel"}}); err != nil {
			return err
		}
	}
	type imageMapping struct {
		images []frontend.Image
		url    string
	}
	imageCache := make(map[frontend.RatingKey]imageMapping)
	for _, p := range programmes {
		if !allowed[p.ChannelID] || !p.End.After(p.Start) {
			continue
		}
		item := programme(p, false)
		if p.Item != 0 {
			mapping, ok := imageCache[p.Item]
			if !ok || !slices.EqualFunc(mapping.images, p.Images, frontend.SameImage) {
				mapping = imageMapping{images: p.Images, url: imageURL(p.Item, "", p.Images)}
				if mapping.url != "" {
					imageCache[p.Item] = mapping
				}
			}
			if mapping.url != "" {
				item.Icon = &xmlIcon{Src: mapping.url}
			}
		}
		row := struct {
			Start   string `xml:"start,attr"`
			Stop    string `xml:"stop,attr"`
			Channel string `xml:"channel,attr"`
			xmlProgramme
		}{Start: p.Start.UTC().Format(timeFormat), Stop: p.End.UTC().Format(timeFormat), Channel: p.ChannelID, xmlProgramme: item}
		if err := e.EncodeElement(row, xml.StartElement{Name: xml.Name{Local: "programme"}}); err != nil {
			return err
		}
	}
	return finish(e)
}

// WriteXtream encodes programmes in lineup order with a per-channel cap.
func WriteXtream(w io.Writer, channels []frontend.LiveChannel, programmes []frontend.LiveProgramme, iconURL func(frontend.LiveProgramme) string) error {
	byChannel := make(map[string][]int, len(channels))
	for j, p := range programmes {
		if len(byChannel[p.ChannelID]) < 10000 {
			byChannel[p.ChannelID] = append(byChannel[p.ChannelID], j)
		}
	}
	e, err := begin(w)
	if err != nil {
		return err
	}
	for _, c := range channels {
		row := xmlChannel{ID: c.ID, Name: c.Name}
		if err := e.EncodeElement(row, xml.StartElement{Name: xml.Name{Local: "channel"}}); err != nil {
			return err
		}
	}
	for _, c := range channels {
		for _, j := range byChannel[c.ID] {
			p := programmes[j]
			if !p.End.After(p.Start) {
				continue
			}
			item := programme(p, true)
			if src := iconURL(p); src != "" {
				item.Icon = &xmlIcon{Src: src}
			}
			row := struct {
				Channel string `xml:"channel,attr"`
				Start   string `xml:"start,attr"`
				Stop    string `xml:"stop,attr"`
				xmlProgramme
			}{Channel: p.ChannelID, Start: p.Start.UTC().Format(timeFormat), Stop: p.End.UTC().Format(timeFormat), xmlProgramme: item}
			if err := e.EncodeElement(row, xml.StartElement{Name: xml.Name{Local: "programme"}}); err != nil {
				return err
			}
		}
	}
	return finish(e)
}
