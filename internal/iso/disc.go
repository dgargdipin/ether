// Adapted from AltMount (internal/importer/archive/iso_expansion.go),
// MIT License, Copyright (c) 2025 Javier Blanco.
// https://github.com/javi11/altmount

package iso

import (
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

// discSuffixPattern matches volume labels like "AVATAR_FIRE_AND_ASH_DISC_1",
// "MOVIE-CD2", "TITLE PART 3". Group 1 is the title; group 2 the disc
// identifier (a number or a single letter).
var discSuffixPattern = regexp.MustCompile(`(?i)^(.+?)[ _.\-]*(?:disc|cd|part|side)[ _.\-]*([0-9]+|[a-z])$`)

// The short D<n> form needs a separator so WORLD2 and SHOW_DS keep their
// literal names.
var shortDiscSuffixPattern = regexp.MustCompile(`(?i)^(.+?)[ _.\-]+d[ _.\-]*([0-9]+)$`)

// GroupKey returns the title key and the disc number. A numbered label
// identifying a title takes precedence. Generic labels need a numbered
// filename identifying the title, with an agreeing ordinal if both give one.
// An image without reliable numbering has disc number 0.
func GroupKey(label, filename string) (key string, disc int) {
	labelKey, labelNum := numberedDisc(label)
	if labelNum > 0 && !genericDiscKey(labelKey) {
		return labelKey, labelNum
	}
	filename = strings.TrimSuffix(filename, filepath.Ext(filename))
	fileKey, fileNum := numberedDisc(filename)
	if fileNum > 0 && !genericDiscKey(fileKey) && (labelNum == 0 || labelNum == fileNum) {
		return fileKey, fileNum
	}
	if key := normaliseKey(label); key != "" {
		return key, 0
	}
	return normaliseKey(filename), 0
}

func numberedDisc(name string) (string, int) {
	name = strings.TrimSpace(name)
	for _, pattern := range []*regexp.Regexp{discSuffixPattern, shortDiscSuffixPattern} {
		if m := pattern.FindStringSubmatch(name); m != nil {
			return normaliseKey(m[1]), discNumber(m[2])
		}
	}
	return "", 0
}

func genericDiscKey(key string) bool {
	switch strings.NewReplacer(" ", "", "_", "", "-", "", ".", "").Replace(key) {
	case "", "BD", "BDMV", "BLURAY", "CD", "DISC", "DISK", "DVD", "DVDVIDEO", "ISO", "UDF", "UHD", "VIDEO", "VIDEOTS":
		return true
	}
	return false
}

func normaliseKey(s string) string {
	return strings.ToUpper(strings.Trim(strings.TrimSpace(s), "_-. "))
}

// discNumber turns "1" into 1 and "A" into 1, "B" into 2.
func discNumber(s string) int {
	if n, err := strconv.Atoi(s); err == nil {
		return n
	}
	if len(s) == 1 {
		if c := strings.ToUpper(s)[0]; c >= 'A' && c <= 'Z' {
			return int(c-'A') + 1
		}
	}
	return 0
}
