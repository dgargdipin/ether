package nzb

import (
	"bufio"
	"compress/gzip"
	"encoding/xml"
	"io"
	"strconv"
	"strings"
	"time"
)

// ReadWithOpeningObserver reads the full response while a bounded side
// parser reports opening article IDs. It preserves the caller's read limit.
func ReadWithOpeningObserver(reader io.Reader, observe func(string, time.Time, bool)) ([]byte, error) {
	if observe == nil {
		return io.ReadAll(reader)
	}
	pr, pw := io.Pipe()
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer pr.Close()
		observeOpeningSegments(pr, observe)
	}()
	data, err := io.ReadAll(io.TeeReader(reader, bestEffortPrefix{pw}))
	pw.Close()
	<-done
	return data, err
}

// The prefix reader closes once it has enough IDs. The actual NZB stream
// must keep draining to its caller after that point.
type bestEffortPrefix struct{ io.Writer }

func (w bestEffortPrefix) Write(p []byte) (int, error) {
	_, _ = w.Writer.Write(p)
	return len(p), nil
}

// observeOpeningSegments consumes only a bounded prefix of a raw or gzipped
// NZB. The ordinary parser still validates the full descriptor and selects
// its files. In particular, XML order is only a hint about the playable file.
func observeOpeningSegments(input io.Reader, observe func(string, time.Time, bool)) {
	r := bufio.NewReader(input)
	var body io.Reader = r
	if magic, _ := r.Peek(2); len(magic) == 2 && magic[0] == 0x1f && magic[1] == 0x8b {
		z, err := gzip.NewReader(r)
		if err != nil {
			return
		}
		defer z.Close()
		body = z
	}
	dec := xml.NewDecoder(io.LimitReader(body, 256<<10))
	dec.Strict, dec.Entity, dec.CharsetReader = false, xml.HTMLEntity, charsetReader
	var path []string
	var posted time.Time
	var media, par2 bool
	par2Found := false
	for remaining := 2; remaining > 0 || !par2Found; {
		token, err := dec.Token()
		if err != nil {
			return
		}
		switch t := token.(type) {
		case xml.StartElement:
			path = append(path, t.Name.Local)
			if len(path) == 1 && path[0] != "nzb" {
				return
			}
			if len(path) == 2 && path[1] == "file" {
				posted, media, par2 = time.Time{}, true, false
				for _, a := range t.Attr {
					switch a.Name.Local {
					case "date":
						if sec, err := strconv.ParseInt(a.Value, 10, 64); err == nil && sec > 0 {
							posted = time.Unix(sec, 0).UTC()
						}
					case "subject":
						name := NameFromSubject(a.Value)
						info := Classify(name)
						par2 = info.Kind == KindPar2 && !IsPar2Volume(name)
						media = !info.Sample && !info.Extra &&
							(info.Kind == KindVideo || info.Kind == KindRAR || info.Kind == KindISO || info.Kind == KindUnknown)
					}
				}
			}
			if len(path) == 4 && path[1] == "file" && path[2] == "segments" && path[3] == "segment" && ((media && remaining > 0) || (par2 && !par2Found)) {
				if par2 || remaining == 2 {
					first := false
					for _, attr := range t.Attr {
						first = first || attr.Name.Local == "number" && attr.Value == "1"
					}
					if !first {
						continue
					}
				}
				var id string
				if err := dec.DecodeElement(&id, &t); err != nil {
					return
				}
				path = path[:len(path)-1]
				id = strings.Trim(strings.TrimSpace(id), "<>")
				if id != "" {
					observe(id, posted, par2)
					if par2 {
						par2Found = true
					} else {
						remaining--
					}
				}
			}
		case xml.EndElement:
			path = path[:len(path)-1]
		}
	}
}
