package plugins

import (
	"encoding/xml"
	"io"
	"strings"

	"github.com/braedonsaunders/ether/internal/artwork"
)

func validRatingIconSVG(data string) bool {
	if len(data) > 8192 || artwork.ValidateSVG([]byte(data)) != nil {
		return false
	}
	// Restrict plugin marks to static geometry and literal presentation values.
	// The console receives the rasterized poster layer, never the SVG.
	decoder := xml.NewDecoder(strings.NewReader(data))
	for {
		token, err := decoder.Token()
		if err == io.EOF {
			return true
		}
		if err != nil {
			return false
		}
		node, ok := token.(xml.StartElement)
		if !ok {
			continue
		}
		if node.Name.Space != "" && node.Name.Space != "http://www.w3.org/2000/svg" {
			return false
		}
		switch node.Name.Local {
		case "svg", "g", "path", "rect", "circle", "ellipse", "line", "polygon", "polyline", "title", "desc":
		default:
			return false
		}
		for _, attr := range node.Attr {
			if attr.Name.Space == "" && attr.Name.Local == "xmlns" && attr.Value == "http://www.w3.org/2000/svg" {
				continue
			}
			if attr.Name.Space != "" || strings.ContainsAny(attr.Value, "\\():;/") && attr.Name.Local != "transform" {
				return false
			}
			switch attr.Name.Local {
			case "viewBox", "width", "height", "x", "y", "x1", "y1", "x2", "y2", "cx", "cy", "r", "rx", "ry",
				"d", "points", "transform", "fill", "stroke", "opacity", "fill-opacity", "stroke-opacity",
				"fill-rule", "stroke-width", "stroke-linecap", "stroke-linejoin", "stroke-miterlimit":
			default:
				return false
			}
		}
	}
}
