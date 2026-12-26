package plex

import "github.com/braedonsaunders/ether/internal/frontends/plex/model"

func markSessionTranscoding(md *model.Metadata) {
	for i := range md.Media {
		for j := range md.Media[i].Part {
			md.Media[i].Part[j].Decision = "transcode"
		}
	}
}

// Session rows share the decision serializer's string identifiers and sorted
// attributes, including nested media. The catalogue/detail models stay intact.
func sessionItem(md *model.Metadata) {
	decisionItem(md)
	for i := range md.Media {
		m := &md.Media[i]
		m.SetAlphabetical()
		for j := range m.Part {
			p := &m.Part[j]
			p.SetAlphabetical()
			for k := range p.Stream {
				p.Stream[k].SetAlphabetical()
			}
		}
	}
}
