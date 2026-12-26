package mediux

import (
	"bytes"
	"fmt"
	"io"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"go.yaml.in/yaml/v3"
)

var entryName = regexp.MustCompile(`^(movie|show)-([0-9]+)-set-([0-9]+)(?:-boxset-[0-9]+)?$`)

func ParseYAML(data []byte) (Set, error) {
	if len(data) == 0 {
		return Set{}, ErrInput
	}
	if len(data) > maxYAML {
		return Set{}, ErrLimit
	}
	dec := yaml.NewDecoder(bytes.NewReader(data))
	var doc yaml.Node
	if err := dec.Decode(&doc); err != nil || len(doc.Content) != 1 {
		return Set{}, ErrInput
	}
	var extra yaml.Node
	if dec.Decode(&extra) != io.EOF {
		return Set{}, ErrInput
	}
	budget := 12 * MaxAssets
	if !validYAML(doc.Content[0], 0, &budget) {
		return Set{}, ErrInput
	}
	metadata := field(doc.Content[0], "metadata")
	if metadata == nil || metadata.Kind != yaml.MappingNode || len(metadata.Content) == 0 {
		return Set{}, ErrInput
	}
	if len(metadata.Content)/2 > MaxSets {
		return Set{}, ErrLimit
	}
	set := Set{Ref: Ref{Kind: ImportedYAML}}
	for i := 0; i < len(metadata.Content); i += 2 {
		name, entry := metadata.Content[i].Value, metadata.Content[i+1]
		match := field(field(entry, "match"), "mapping_id")
		kind := Kind(value(field(entry, "run_definition")))
		if kind != Movie && kind != Show {
			return Set{}, ErrInput
		}
		var ref Ref
		if fields := entryName.FindStringSubmatch(name); len(fields) == 4 && fields[1] == string(kind) {
			ref.ID, _ = positiveID(fields[3])
			ref.Kind = kind
		}
		target := Target{Kind: kind, Season: -1, Provider: "tmdb"}
		if kind == Show {
			target.Provider = "tvdb"
		}
		if id := value(match); id != "" && id != "null" {
			var err error
			target.ProviderID, err = positiveID(id)
			if err != nil {
				return Set{}, err
			}
		}
		add := func(slot AssetKind, key string, obj *yaml.Node, target Target) error {
			raw := value(field(obj, key))
			if raw == "" {
				return nil
			}
			art, err := yamlArt(raw)
			if err != nil {
				return err
			}
			if len(set.Assets) >= MaxAssets {
				return ErrLimit
			}
			set.Assets = append(set.Assets, Asset{Set: ref, Kind: slot, Target: target, Art: art})
			return nil
		}
		for _, slot := range []struct {
			kind AssetKind
			key  string
		}{{Poster, "url_poster"}, {Backdrop, "url_background"}, {Logo, "url_logo"}} {
			if err := add(slot.kind, slot.key, entry, target); err != nil {
				return Set{}, err
			}
		}
		if seasons := field(entry, "seasons"); seasons != nil {
			if kind != Show || seasons.Kind != yaml.MappingNode {
				return Set{}, ErrInput
			}
			for i := 0; i < len(seasons.Content); i += 2 {
				number, err := coordinate(seasons.Content[i].Value, 0)
				if err != nil {
					return Set{}, err
				}
				season := seasons.Content[i+1]
				parent := target
				parent.Season = number
				if err := add(SeasonPoster, "url_poster", season, parent); err != nil {
					return Set{}, err
				}
				if err := add(Backdrop, "url_background", season, parent); err != nil {
					return Set{}, err
				}
				if episodes := field(season, "episodes"); episodes != nil {
					if episodes.Kind != yaml.MappingNode {
						return Set{}, ErrInput
					}
					for j := 0; j < len(episodes.Content); j += 2 {
						ep, err := coordinate(episodes.Content[j].Value, 1)
						if err != nil {
							return Set{}, err
						}
						child := parent
						child.Episode = ep
						if err := add(TitleCard, "url_poster", episodes.Content[j+1], child); err != nil {
							return Set{}, err
						}
					}
				}
			}
		}
	}
	if len(set.Assets) == 0 {
		return Set{}, ErrInput
	}
	return set, nil
}

func validYAML(node *yaml.Node, depth int, budget *int) bool {
	*budget--
	if *budget < 0 || depth > 12 || node.Anchor != "" || node.Kind == yaml.AliasNode {
		return false
	}
	switch node.Kind {
	case yaml.MappingNode:
		seen := make(map[string]bool, len(node.Content)/2)
		for i := 0; i < len(node.Content); i += 2 {
			key := node.Content[i]
			if key.Kind != yaml.ScalarNode || key.Anchor != "" || key.Value == "<<" || seen[key.Value] ||
				!validYAML(node.Content[i+1], depth+1, budget) {
				return false
			}
			seen[key.Value] = true
		}
	case yaml.ScalarNode:
		return len(node.Value) <= 4096 && (node.Tag == "!!int" || node.Tag == "!!str" || node.Tag == "!!null" || node.Tag == "!!bool")
	default:
		return false
	}
	return true
}

func field(node *yaml.Node, key string) *yaml.Node {
	if node == nil || node.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i < len(node.Content); i += 2 {
		if node.Content[i].Value == key {
			return node.Content[i+1]
		}
	}
	return nil
}

func value(node *yaml.Node) string {
	if node != nil && node.Kind == yaml.ScalarNode && node.Tag != "!!null" {
		return node.Value
	}
	return ""
}

func coordinate(raw string, minimum int) (int, error) {
	n, err := strconv.Atoi(raw)
	if err != nil || n < minimum || n > 9999 || !decimalID.MatchString(raw) {
		return 0, ErrInput
	}
	return n, nil
}

func yamlArt(raw string) (Art, error) {
	u, err := url.Parse(raw)
	if err != nil || !exactHost(u, ImageHost) {
		return Art{}, fmt.Errorf("%w: YAML artwork must use the MediUX image host", ErrInput)
	}
	var art Art
	switch {
	case strings.HasPrefix(u.Path, "/assets/jpg/"):
		name, ok := strings.CutSuffix(strings.TrimPrefix(u.Path, "/assets/jpg/"), ".jpg")
		if !ok {
			return Art{}, ErrInput
		}
		art = Art{ID: name, Extension: "jpg", JPEG: true}
	case strings.HasPrefix(u.Path, "/assets/original/"):
		id, ext, _ := strings.Cut(strings.TrimPrefix(u.Path, "/assets/original/"), ".")
		art = Art{ID: id, Extension: ext}
	default:
		return Art{}, ErrInput
	}
	// A JPG export identifies the asset but not its original extension.
	if _, err := art.ImageURL(art.JPEG); err != nil {
		return Art{}, ErrInput
	}
	return art, nil
}
