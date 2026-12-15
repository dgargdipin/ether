package releaseparse

import (
	"strings"
	"unicode"
)

var streamingServices = map[string]bool{
	"ALL4": true, "IP": true, "ITVX": true, "MY5": true,
	"DSNP": true, "AMZN": true, "ATVP": true, "NF": true, "HMAX": true, "MAX": true,
	"PCOK": true, "HULU": true, "STAN": true, "CRAV": true, "APTV": true, "APTV+": true,
	"CR": true, "PMTP": true, "PPLUS": true, "SHO": true, "RKTN": true, "VIKI": true,
}

func HasStreamingServiceTag(name, group string) bool {
	tokens := strings.FieldsFunc(strings.ToUpper(name), func(char rune) bool {
		return char != '+' && !unicode.IsLetter(char) && !unicode.IsDigit(char)
	})
	afterResolution := false
	for index, token := range tokens {
		if streamingServices[token] {
			last := index == len(tokens)-1 || (index == len(tokens)-2 && containers[strings.ToLower(tokens[index+1])])
			if last && strings.EqualFold(token, group) {
				continue
			}
			beforeWeb := index+1 < len(tokens) && (tokens[index+1] == "WEB" || tokens[index+1] == "WEBDL")
			if afterResolution || beforeWeb {
				return true
			}
		}
		switch token {
		case "360P", "480P", "540P", "576P", "720P", "1080I", "1080P", "1440P", "2160P", "4320P":
			afterResolution = true
		}
	}
	return false
}
