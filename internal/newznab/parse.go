package newznab

import (
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/logredact"
	"github.com/braedonsaunders/ether/internal/releaseparse"
)

func releaseID(indexer, guid, fallback string) string {
	key := guid
	if key == "" {
		key = fallback
	}
	h := sha1.Sum([]byte(indexer + "|" + key))
	return hex.EncodeToString(h[:])
}

// An invalid positive enclosure length must not fall back to the size attribute.
func enclosureLength(raw string) int64 {
	raw = strings.TrimSpace(raw)
	if n, err := strconv.ParseInt(raw, 10, 64); err == nil {
		return max(n, 0)
	}
	if n, _ := strconv.ParseFloat(raw, 64); n > 0 {
		return 1 << 53
	}
	return 0
}

func parseDate(s string) time.Time {
	s = strings.TrimSpace(s)
	if s == "" {
		return time.Time{}
	}
	for _, layout := range []string{
		time.RFC1123Z, time.RFC1123, time.RFC822Z, time.RFC822, time.RFC3339,
		"Mon, 02 Jan 2006 15:04:05 -0700", "2006-01-02 15:04:05",
		// Single-digit days ("Mon, 2 Jan 2006"), which RFC1123 layouts reject.
		"Mon, 2 Jan 2006 15:04:05 -0700", "Mon, 2 Jan 2006 15:04:05 MST",
	} {
		if t, err := time.Parse(layout, s); err == nil {
			return t
		}
	}
	return time.Time{}
}

type feedEnclosure struct {
	url, length, mediaType string
}

type rawItem struct {
	prowlarrLabel, prowlarrID, hydraLabel, originLabel, originID string

	title, guid, guidAttr, link, pubDate string
	enclosure                            feedEnclosure
	size                                 int64
	grabs                                int
	subs                                 []string
	audioLangs                           []string
	password                             bool
	private                              bool
	category                             int
	poster                               string
	usenetDate                           string
	// Torznab
	infoHash, magnet      string
	seeders, peers, files int
	// debridCached holds the debrid kinds a cachedon attribute named.
	debridCached []string
	ids          core.IDs
}

// Keep the first enclosure with a URL. A URL-less enclosure can still
// describe a link-only release when no enclosure carries a download URL.
func (r *rawItem) addEnclosure(enc feedEnclosure) {
	if r.enclosure.url == "" && (enc.url != "" || r.enclosure == (feedEnclosure{})) {
		r.enclosure = enc
	}
}

func (r *rawItem) addCategory(value string) {
	for _, token := range strings.FieldsFunc(value, func(c rune) bool {
		return c == '>' || c == ',' || unicode.IsSpace(c)
	}) {
		if n, err := strconv.Atoi(token); err == nil && n > 0 {
			if r.category == 0 || (!standardCategory(r.category) && standardCategory(n)) {
				r.category = n
			}
		}
	}
}

func (r *rawItem) addSize(value string) {
	if n, err := strconv.ParseInt(strings.TrimSpace(value), 10, 64); err == nil {
		r.size = n
	}
}

// maxGUIDAttr bounds a release identifier kept by bareGUID.
const maxGUIDAttr = 256

// plainGUIDBytes is bareGUID's cheap part: 1 to maxGUIDAttr ASCII letters,
// digits and "-._~". Links, paths (plain or percent-encoded), key=value
// credentials, spaces and control characters fail it.
func plainGUIDBytes(guid string) bool {
	if guid == "" || len(guid) > maxGUIDAttr {
		return false
	}
	for i := range len(guid) {
		c := guid[i]
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '.' || c == '_' || c == '~') {
			return false
		}
	}
	return true
}

// bareGUID returns guid when it is a bare release identifier, the id an
// indexer answers t=get&id= for: plainGUIDBytes, then nothing a log redactor
// would mask (a signed token, for one). Anything else gives "".
func bareGUID(guid string) string {
	guid = strings.TrimSpace(guid)
	if !plainGUIDBytes(guid) || logredact.String(guid) != guid {
		return ""
	}
	return guid
}

func (r rawItem) toRelease(indexer string) core.Release {
	name := strings.TrimSpace(r.title)
	// The refetch id is the guid attribute when it is bare, with or without
	// a <guid> element; else the item's own <guid> element when it is bare;
	// else none. An unsafe attribute with no <guid> element gives none, even
	// though the fallback below still copies it into GUID.
	refetch := bareGUID(r.guidAttr)
	if refetch == "" && r.guid != "" {
		refetch = bareGUID(r.guid)
	}
	if r.guid == "" {
		r.guid = r.guidAttr
	}
	length := enclosureLength(r.enclosure.length)
	if r.size == 0 {
		r.addSize(r.enclosure.length)
	}
	// <link> is the NZB on most indexers, but some put the release's details
	// page there and the NZB only in <enclosure url> (which is what Sonarr and
	// Radarr download). Use <link> only when it is an NZB download.
	nzbURL := r.link
	if r.enclosure.url != "" && !IsMagnetLink(r.enclosure.url) && (nzbURL == "" || !looksLikeNZBDownload(nzbURL)) {
		nzbURL = r.enclosure.url
	}
	usenetDate := parseDate(r.usenetDate)
	pub := parseDate(r.pubDate)
	if pub.IsZero() {
		pub = usenetDate
	}
	rel := core.Release{
		GUID: r.guid, GUIDAttr: refetch, Indexer: indexer, Name: name, NZBURL: nzbURL,
		Size: r.size, EnclosureLength: length, PubDate: pub, UsenetDate: usenetDate, Poster: strings.TrimSpace(r.poster),
		Grabs: r.grabs, Password: r.password, Category: r.category,
		IndexerSubtitles:      r.subs,
		IndexerAudioLanguages: r.audioLangs,
		TitleIDs:              r.ids,
	}
	// The id keeps its original link-first input so stored releases, pins and
	// cached NZBs keep their ids.
	idURL := r.link
	if idURL == "" {
		idURL = r.enclosure.url
	}
	rel.Origin = r.releaseOrigin()
	rel.ID = releaseID(indexer, r.guid, idURL+name)
	if name != "" {
		rel.Info = releaseparse.Parse(name)
	}
	// The indexer's stated audio languages rank alongside languages the
	// title names; probed tracks still replace both during selection.
	rel.Info.Languages = releaseparse.MergeStatedAudio(rel.Info, r.audioLangs)
	rel.Seeders, rel.Peers, rel.FileCount = r.seeders, r.peers, r.files
	rel.DebridCached = r.debridCached
	magnet := r.magnet
	if magnet == "" && IsMagnetLink(r.link) {
		magnet = r.link
	}
	if magnet == "" && IsMagnetLink(r.enclosure.url) {
		magnet = r.enclosure.url
	}
	if IsMagnetLink(rel.NZBURL) {
		rel.NZBURL = "" // a magnet is not a downloadable document
	}
	rel.MagnetURL = magnet
	rel.InfoHash = NormalizeInfoHash(r.infoHash)
	if rel.InfoHash == "" && magnet != "" {
		rel.InfoHash = InfoHashFromMagnet(magnet)
	}
	if rel.InfoHash != "" || magnet != "" || strings.Contains(strings.ToLower(r.enclosure.mediaType), "bittorrent") {
		rel.Protocol = core.ProtocolTorrent
		rel.Private = r.private
		if rel.Private {
			rel.SetTorrentSource(magnet, nil)
			if strings.HasPrefix(strings.ToLower(rel.GUID), "magnet:") {
				rel.GUID = rel.MagnetURL
			}
			// Every completed item counts for the process-wide record
			// as it is parsed, whatever later happens to the response.
			core.NotePrivate(context.Background(), []core.Release{rel})
		}
	}
	return rel
}

// parseFeed parses an RSS/XML or JSON search response, translating
// Newznab error documents into typed errors.
func parseFeed(body []byte, indexer string) ([]core.Release, error) {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return nil, fmt.Errorf("newznab: empty response")
	}
	if trimmed[0] == '{' || trimmed[0] == '[' {
		return parseJSONFeed(trimmed, indexer)
	}
	return parseXMLFeed(trimmed, indexer)
}

func parseXMLFeed(body []byte, indexer string) ([]core.Release, error) {
	return parseXMLStream(bytes.NewReader(body), indexer, nil)
}

func parseXMLStream(reader io.Reader, indexer string, arrived func([]core.Release)) ([]core.Release, error) {
	dec := xml.NewDecoder(reader)
	// Indexer feeds are often not well-formed XML: a bare "&" in a link or
	// description, or an HTML entity ("&nbsp;"). One bad character must not
	// fail the whole search.
	dec.Strict = false
	dec.Entity = xml.HTMLEntity
	var out []core.Release
	var cur *rawItem
	var depth, itemDepth int
	var seenRoot, inChannel bool
	var field string
	var value strings.Builder
	for {
		tok, err := dec.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("newznab: parse response: %w", err)
		}
		switch t := tok.(type) {
		case xml.StartElement:
			name := t.Name.Local
			if depth == 0 {
				if seenRoot || (name != "rss" && name != "error") {
					return nil, fmt.Errorf("newznab: invalid search response")
				}
				seenRoot = true
			}
			depth++
			if depth == 2 && name == "channel" {
				inChannel = true
			}
			if cur == nil {
				switch name {
				case "error":
					code, _ := strconv.Atoi(xmlAttr(t, "code"))
					return nil, documentError(code, xmlAttr(t, "description"))
				case "item":
					if depth == 2 || (depth == 3 && inChannel) {
						cur = &rawItem{}
						itemDepth = depth
					}
				}
				continue
			}
			if depth != itemDepth+1 {
				if field == "prowlarrindexer" {
					field = ""
					value.Reset()
					cur.prowlarrLabel = ""
				}
				continue
			}
			switch name {
			case "enclosure":
				cur.addEnclosure(feedEnclosure{xmlAttr(t, "url"), xmlAttr(t, "length"), xmlAttr(t, "type")})
			case "attr":
				val := xmlAttr(t, "value")
				if val == "" {
					val = xmlAttr(t, "number")
				}
				applyAttr(cur, strings.ToLower(xmlAttr(t, "name")), val)
			case "prowlarrindexer":
				cur.prowlarrID = xmlAttr(t, "id")
				field = name
			case "title", "guid", "link", "pubDate", "poster", "usenetDate", "usenetdate", "size", "category":
				field = name
			}
		case xml.CharData:
			if depth == 0 {
				outside := string(t)
				if !seenRoot {
					outside = strings.TrimPrefix(outside, "\uFEFF")
				}
				if strings.TrimSpace(outside) != "" {
					return nil, fmt.Errorf("newznab: invalid search response")
				}
			}
			if field != "" && depth == itemDepth+1 {
				value.Write(t)
			}
		case xml.EndElement:
			if cur != nil && depth == itemDepth+1 && field != "" {
				cur.applyElement(field, value.String())
				field = ""
				value.Reset()
			}
			if cur != nil && depth == itemDepth {
				rel := cur.toRelease(indexer)
				out = append(out, rel)
				if arrived != nil {
					arrived([]core.Release{rel})
				}
				cur = nil
			}
			if depth == 2 {
				inChannel = false
			}
			depth--
		}
	}

	if !seenRoot {
		return nil, fmt.Errorf("newznab: invalid search response")
	}
	return out, nil
}

func xmlAttr(element xml.StartElement, name string) string {
	for _, attr := range element.Attr {
		if attr.Name.Local == name {
			return attr.Value
		}
	}
	return ""
}

func (r *rawItem) applyElement(name, value string) {
	switch name {
	case "prowlarrindexer":
		r.prowlarrLabel = value
	case "title":
		r.title += value
	case "guid":
		r.guid += value
	case "link":
		r.link += value
	case "pubDate":
		r.pubDate += value
	case "poster":
		r.poster += value
	case "usenetDate", "usenetdate":
		r.usenetDate += value
	case "size":
		r.addSize(value)
	case "category":
		r.addCategory(value)
	}
}

// attrLanguages reads a Newznab language list ("subs", "language").
// Indexers separate the languages with commas, semicolons, slashes or " - "
// and write names or ISO codes ("English, French", "eng - spa"); anything
// that is not a language ("None", "Yes", "Multi") is dropped. ISO 639-2
// codes ("ger", "deu") are folded by releaseparse via langtag.ParseBCP47.
func attrLanguages(val string) []string {
	fields := strings.FieldsFunc(strings.ReplaceAll(val, " - ", ","), func(r rune) bool {
		return r == ',' || r == ';' || r == '/' || r == '|'
	})
	var out []string
	for _, f := range fields {
		f = strings.TrimSpace(f)
		if f == "" || !releaseparse.KnownLanguage(f) {
			continue
		}
		name := releaseparse.LanguageName(f)
		dup := false
		for _, have := range out {
			dup = dup || have == name
		}
		if !dup {
			out = append(out, name)
		}
	}
	return out
}

func applyAttr(r *rawItem, name, val string) {
	// Some indexers pad attribute names ("subs ").
	switch name = strings.TrimSpace(name); name {
	case "hydraindexername":
		r.hydraLabel = val
	case "indexer":
		r.originLabel = val
	case "indexerid":
		r.originID = val
	case "subs", "subtitles":
		r.subs = appendLanguages(r.subs, attrLanguages(val))
	case "language", "languages":
		// Audio languages; an item repeats the attribute once per language.
		r.audioLangs = appendLanguages(r.audioLangs, attrLanguages(val))
	case "imdb", "imdbid":
		v := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(val)), "tt")
		if n, err := strconv.ParseInt(v, 10, 64); err == nil && n > 0 && len(v) <= 10 {
			r.ids.IMDB = fmt.Sprintf("tt%07d", n)
		}
	case "tmdb", "tmdbid":
		if n, err := strconv.ParseInt(strings.TrimSpace(val), 10, 64); err == nil && n > 0 {
			r.ids.TMDB = n
		}
	case "tvdb", "tvdbid":
		if n, err := strconv.ParseInt(strings.TrimSpace(val), 10, 64); err == nil && n > 0 {
			r.ids.TVDB = n
		}
	case "size":
		r.addSize(val)
	case "grabs", "grab":
		if n, err := strconv.Atoi(val); err == nil {
			r.grabs = n
		}
	case "password", "haspassword":
		r.password = val == "1" || strings.EqualFold(val, "true") || strings.EqualFold(val, "yes")
	case "category":
		r.addCategory(val)
	case "poster":
		r.poster = val
	case "usenetdate", "usenet_date":
		r.usenetDate = val
	case "guid":
		if r.guidAttr == "" {
			r.guidAttr = val
		}
	// Torznab attributes.
	case "infohash":
		r.infoHash = val
	case "magneturl":
		r.magnet = val
	case "seeders":
		if n, err := strconv.Atoi(val); err == nil {
			r.seeders = n
		}
	case "peers":
		if n, err := strconv.Atoi(val); err == nil {
			r.peers = n
		}
	case "files":
		if n, err := strconv.Atoi(val); err == nil && n > 0 {
			r.files = n
		}
	case "private":
		r.private = val == "1" || strings.EqualFold(val, "true") || strings.EqualFold(val, "yes")
	case "cachedon":
		// Debrid services a feed (e.g. a cached feed) reports holding the
		// torrent; a hint only, as an add-on's marker is.
		for _, code := range strings.Split(val, ",") {
			kind := cachedOnKinds[strings.ToLower(strings.TrimSpace(code))]
			if kind != "" && !slices.Contains(r.debridCached, kind) {
				r.debridCached = append(r.debridCached, kind)
			}
		}
	}
}

// appendLanguages adds the languages list does not already hold.
func appendLanguages(list, langs []string) []string {
	for _, l := range langs {
		if !slices.Contains(list, l) {
			list = append(list, l)
		}
	}
	return list
}

// cachedOnKinds maps the Torznab cachedon codes to debrid kinds.
var cachedOnKinds = map[string]string{
	"rd": config.DebridRealDebrid,
	"ad": config.DebridAllDebrid,
	"tb": config.DebridTorBox,
}

// --- JSON ---

func parseJSONFeed(body []byte, indexer string) ([]core.Release, error) {
	return parseJSONStream(bytes.NewReader(body), indexer, nil)
}

func decodeJSONItem(it map[string]any, indexer string) core.Release {
	r := rawItem{
		title:      asString(it["title"]),
		guid:       asString(it["guid"]),
		link:       asString(it["link"]),
		pubDate:    asString(it["pubDate"]),
		poster:     asString(it["poster"]),
		usenetDate: asString(it["usenetDate"]),
	}
	if r.usenetDate == "" {
		r.usenetDate = asString(it["usenetdate"])
	}
	if g, ok := it["guid"].(map[string]any); ok {
		r.guid = asString(g["#text"])
	}
	r.addSize(asString(it["size"]))
	r.addJSONCategory(it["category"])
	enc := it["enclosure"]
	if list, ok := enc.([]any); ok {
		for _, candidate := range list {
			r.addJSONEnclosure(candidate)
		}
	} else {
		r.addJSONEnclosure(enc)
	}
	for _, a := range attrList(it) {
		name := strings.ToLower(strings.TrimSpace(asString(a["name"])))
		value := a["value"]
		if asString(value) == "" {
			value = a["number"]
		}
		switch name {
		case "category":
			r.addJSONCategory(value)
		case "hydraindexername", "indexer":
			if label, ok := value.(string); ok {
				applyAttr(&r, name, label)
			}
		case "indexerid":
			switch value.(type) {
			case string, json.Number:
				applyAttr(&r, name, asString(value))
			}
		default:
			applyAttr(&r, name, asString(value))
		}
	}
	return r.toRelease(indexer)
}

func (r *rawItem) addJSONCategory(value any) {
	switch v := value.(type) {
	case []any:
		for _, category := range v {
			r.addJSONCategory(category)
		}
	case map[string]any:
		r.addCategory(asString(v["#text"]))
	default:
		r.addCategory(asString(v))
	}
}

func (r *rawItem) addJSONEnclosure(value any) {
	enc, ok := value.(map[string]any)
	if !ok {
		return
	}
	attrs, _ := enc["@attributes"].(map[string]any)
	field := func(name string) string {
		if text := asString(attrs[name]); text != "" {
			return text
		}
		return asString(enc[name])
	}
	r.addEnclosure(feedEnclosure{field("url"), field("length"), field("type")})
}

func attrList(item map[string]any) []map[string]any {
	var out []map[string]any
	collect := func(v any) {
		switch vv := v.(type) {
		case []any:
			for _, e := range vv {
				if m, ok := e.(map[string]any); ok {
					if at, ok := m["@attributes"].(map[string]any); ok {
						out = append(out, at)
					} else {
						out = append(out, m)
					}
				}
			}
		case map[string]any:
			if at, ok := vv["@attributes"].(map[string]any); ok {
				out = append(out, at)
			} else {
				out = append(out, vv)
			}
		}
	}
	for _, key := range []string{"attr", "attributes"} {
		if v, ok := item[key]; ok {
			collect(v)
		}
	}
	// Nested under a namespaced key like "newznab:attr".
	for k, v := range item {
		if strings.HasSuffix(k, ":attr") {
			collect(v)
		}
	}
	return out
}

func asString(v any) string {
	switch vv := v.(type) {
	case string:
		return vv
	case json.Number:
		// Preserve the original token so sizes cannot round into integers.
		return vv.String()
	case nil:
		return ""
	default:
		return fmt.Sprint(vv)
	}
}

// standardCategory reports a Newznab standard category (1000–8999);
// site-specific categories are numbered from 10000.
func standardCategory(n int) bool { return n >= 1000 && n < 10000 }

// looksLikeNZBDownload reports whether a feed link is an NZB download rather
// than a details page: the Newznab get call, a getnzb path or an .nzb file.
func looksLikeNZBDownload(raw string) bool {
	l := strings.ToLower(raw)
	if strings.HasPrefix(l, "magnet:") {
		return true
	}
	if strings.Contains(l, "t=get") || strings.Contains(l, "/getnzb") || strings.Contains(l, "/download") || strings.Contains(l, ".nzb") {
		return true
	}
	return false
}
