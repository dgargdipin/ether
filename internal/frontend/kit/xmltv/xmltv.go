// Package xmltv streams the wire formats used by the IPTV guide exports.
package xmltv

import (
	"encoding/xml"
	"fmt"
	"io"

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
type xmlProgramme struct {
	Start       string      `xml:"start,attr"`
	Stop        string      `xml:"stop,attr"`
	Channel     string      `xml:"channel,attr"`
	Title       string      `xml:"title"`
	Description string      `xml:"desc,omitempty"`
	Episode     string      `xml:"sub-title,omitempty"`
	Number      *xmlEpisode `xml:"episode-num,omitempty"`
	Rating      string      `xml:"rating>value,omitempty"`
	Icon        *xmlIcon    `xml:"icon,omitempty"`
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
	imageCache := make(map[frontend.RatingKey]string)
	for _, p := range programmes {
		if !allowed[p.ChannelID] || !p.End.After(p.Start) {
			continue
		}
		item := xmlProgramme{Start: p.Start.UTC().Format(timeFormat), Stop: p.End.UTC().Format(timeFormat), Channel: p.ChannelID, Title: p.Title, Description: p.Summary, Episode: p.EpisodeTitle, Rating: p.Rating}
		if p.Item != 0 {
			src, ok := imageCache[p.Item]
			if !ok {
				src = imageURL(p.Item, "", p.Images)
				imageCache[p.Item] = src
			}
			if src != "" {
				item.Icon = &xmlIcon{Src: src}
			}
		}
		if p.Season > 0 && p.Episode > 0 {
			item.Number = &xmlEpisode{System: "xmltv_ns", Value: fmt.Sprintf("%d.%d.", p.Season-1, p.Episode-1)}
		}
		if err := e.EncodeElement(item, xml.StartElement{Name: xml.Name{Local: "programme"}}); err != nil {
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
		row := struct {
			ID   string `xml:"id,attr"`
			Name string `xml:"display-name"`
		}{ID: c.ID, Name: c.Name}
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
			var icon *xmlIcon
			if src := iconURL(p); src != "" {
				icon = &xmlIcon{Src: src}
			}
			row := struct {
				Channel string   `xml:"channel,attr"`
				Start   string   `xml:"start,attr"`
				Stop    string   `xml:"stop,attr"`
				Title   string   `xml:"title"`
				Desc    string   `xml:"desc"`
				Icon    *xmlIcon `xml:"icon,omitempty"`
			}{Icon: icon, Channel: c.ID, Start: p.Start.UTC().Format(timeFormat), Stop: p.End.UTC().Format(timeFormat), Title: p.Title, Desc: p.Summary}
			if err := e.EncodeElement(row, xml.StartElement{Name: xml.Name{Local: "programme"}}); err != nil {
				return err
			}
		}
	}
	return finish(e)
}
