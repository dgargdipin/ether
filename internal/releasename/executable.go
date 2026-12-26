// Package releasename recognizes filename suffixes in indexer titles and posted files.
package releasename

import (
	"regexp"
	"strings"
)

var (
	yencTail        = regexp.MustCompile(`(?i)\s*(?:-\s*)?yenc\b.*$`)
	trailingBracket = regexp.MustCompile(`\s*\[[^\]]{1,24}\]\s*$`)
	executableTail  = regexp.MustCompile(`(?i)\.(exe|scr|bat|cmd|com|msi|lnk|vbs|js|jar|apk|ps1|pif|hta)` +
		`(?:[ ._\t-]+` + volumeTag + `|\s*\((?:` + volumeTag + `|\d+/\d+)\)` +
		`|[ ._\t-]+(?:password(?:[ ._-]*protected|ed)?|pass|pwd)(?:\s*[:=]\s*\S+)?` +
		`|\s*(?:\{\{[^{}]+\}\}|\((?:password(?:ed)?|pass|pwd)\b[^()]*\)|\[(?:password(?:ed)?|pass|pwd)\b[^\[\]]*\]))*$`)
	mediaExtension = regexp.MustCompile(`(?i)\.(?:mkv|mp4|m4v|avi|mov|wmv|ts|m2ts|mts|webm|mpg|mpeg|vob|divx|flv|ogm|asf|3gp|iso|rar|zip|7z|flac|mp3|m4a|m4b|aac|ogg|opus|wav|epub|mobi|azw3|cbz|cbr|pdf)$`)
)

const volumeTag = `(?:par2?|vol(?:ume)?[ ._-]*\d+(?:[+-]\d+)?|part[ ._-]*\d+|\d{3,4})`

// IsExecutable reports whether an indexer title names an executable. An
// unambiguous executable extension (.bat, .cmd, .exe, .scr, .msi, .ps1, .vbs,
// .lnk, .pif, .apk, .hta) always counts. A bare .com, .js or .jar can end a
// real title, so those count only after a media extension when there is no
// explicit filename.
func IsExecutable(name string) bool {
	if !strings.Contains(name, ".") {
		return false
	}
	name = strings.TrimRight(TrimFileDecorations(name), " ._-\t")
	match := executableTail.FindStringSubmatchIndex(name)
	if match == nil {
		return false
	}
	switch strings.ToLower(name[match[2]:match[3]]) {
	case "com", "js", "jar":
		return mediaExtension.MatchString(name[:match[0]])
	default:
		return true
	}
}

// IsExecutableFile checks a known filename, including its password, repair,
// or volume suffixes. File lists and explicit file picks supply that context.
func IsExecutableFile(name string) bool {
	return strings.Contains(name, ".") && executableTail.MatchString(strings.TrimRight(TrimFileDecorations(name), " ._-\t"))
}

// TrimFileDecorations removes common Usenet subject and release-name suffix tags.
func TrimFileDecorations(name string) string {
	name = strings.TrimSpace(name)
	name = strings.TrimSpace(yencTail.ReplaceAllString(name, ""))
	name = strings.Trim(name, `"'`)
	for trailingBracket.MatchString(name) {
		next := strings.TrimSpace(trailingBracket.ReplaceAllString(name, ""))
		if next == "" || next == name {
			break
		}
		name = strings.Trim(next, `"'`)
	}
	return strings.TrimSpace(name)
}
