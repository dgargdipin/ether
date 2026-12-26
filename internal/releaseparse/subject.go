package releaseparse

import (
	"regexp"
	"strings"

	"github.com/braedonsaunders/ether/internal/nzb"
)

var multipartSubject = regexp.MustCompile(`^\[\s*\d{1,5}\s*/\s*\d{1,5}\s*\]\s*[-–—]\s*"([^"]+)"`)

// These are UTF-8 dashes read as Windows-1252 or repeatedly as Latin-1.
// Replace just the damaged punctuation and leave the rest of the name intact.
var brokenDashes = strings.NewReplacer(
	"â€“", "–", "â€”", "—",
	"â\u0080\u0093", "–", "â\u0080\u0094", "—",
	"Ã¢Â\u0080Â\u0093", "–", "Ã¢Â\u0080Â\u0094", "—",
	"Ã\u0083Â¢Ã\u0082Â\u0080Ã\u0082Â\u0093", "–", "Ã\u0083Â¢Ã\u0082Â\u0080Ã\u0082Â\u0094", "—",
)

// SourceFilename unwraps an indexed multipart subject and repairs damaged
// dashes. Ordinary release names, including bracketed group tags, pass through.
func SourceFilename(name string) string {
	if strings.ContainsAny(name, "âÃ") {
		name = brokenDashes.Replace(name)
	}
	if subject := strings.TrimSpace(name); strings.HasPrefix(subject, "[") && strings.ContainsRune(subject, '"') {
		if m := multipartSubject.FindStringSubmatch(subject); m != nil {
			switch nzb.Classify(m[1]).Kind {
			case nzb.KindVideo, nzb.KindISO, nzb.KindRAR, nzb.KindSevenZip, nzb.KindZIP:
				return strings.TrimSpace(m[1])
			}
		}
	}
	return name
}
