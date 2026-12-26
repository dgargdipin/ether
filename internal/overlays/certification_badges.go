package overlays

import (
	"bytes"
	"context"
	"embed"
	"encoding/xml"
	"image"
	"image/draw"
	"image/png"
	"io"
	"regexp"
	"strings"
	"sync"

	"github.com/braedonsaunders/ether/internal/artwork"
	"github.com/braedonsaunders/ether/internal/contentrating"
	xdraw "golang.org/x/image/draw"
)

//go:embed certification_badges/*.svg
var certificationAssets embed.FS

const certificationArtworkVersion = "commons-certifications-v3"

var certificationRasterizer = artwork.NewEmbeddedSVGRasterizer()

// Only embedded artwork can enter this process-wide cache.
var certifications = func() map[string]*certificationAsset {
	entries, _ := certificationAssets.ReadDir("certification_badges")
	assets := make(map[string]*certificationAsset, len(entries))
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".svg") {
			continue
		}
		key := strings.TrimSuffix(entry.Name(), ".svg")
		assets[key] = &certificationAsset{file: "certification_badges/" + entry.Name()}
	}
	return assets
}()

type certificationAsset struct {
	file string
	mu   sync.Mutex
	img  image.Image
}

var certificationLabelDashes = strings.NewReplacer("‐", "-", "‑", "-", "–", "-", "_", "-")

func certificationBadgeKey(country, label string) string {
	label = strings.ToLower(strings.Join(strings.Fields(label), ""))
	label = certificationLabelDashes.Replace(label)
	switch country {
	case "US", "PR", "VI":
		country = "US"
		if contentrating.IsNotRated(label) {
			label = "nr"
		}
	case "DE":
		label = strings.TrimPrefix(label, "fsk")
	case "AU":
		if label == "ma" || label == "ma15" {
			label = "ma15+"
		} else if label == "r18" {
			label = "r18+"
		}
	case "BR":
		if label == "livre" || label == "al" {
			label = "l"
		}
	case "NZ":
		if label == "16" || label == "18" {
			label = "r" + label
		}
	}
	key := strings.ToLower(country) + "-" + label
	if certifications[key] == nil {
		return ""
	}
	return key
}

func loadCertificationBadge(ctx context.Context, key string) image.Image {
	asset := certifications[key]
	if asset == nil {
		return nil
	}
	asset.mu.Lock()
	defer asset.mu.Unlock()
	if asset.img == nil {
		svg, err := certificationAssets.ReadFile(asset.file)
		if err != nil {
			return nil
		}
		svg, err = certificationRasterInput(svg)
		if err != nil {
			return nil
		}
		data, _, err := certificationRasterizer.Rasterize(ctx, key, svg, artwork.RasterOptions{Height: 128, Format: "png"})
		if err != nil {
			return nil
		}
		asset.img, _ = png.Decode(bytes.NewReader(data))
	}
	return asset.img
}

var certificationClassSelector = regexp.MustCompile(`^\.[A-Za-z_][A-Za-z0-9_-]*$`)

// Adapt non-painting editor metadata and simple class styles to the bounded
// SVG renderer's supported representation.
func certificationRasterInput(data []byte) ([]byte, error) {
	decoder := xml.NewDecoder(bytes.NewReader(data))
	var out bytes.Buffer
	encoder := xml.NewEncoder(&out)
	classes := make(map[string]string)
	for {
		token, err := decoder.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
		switch node := token.(type) {
		case xml.ProcInst, xml.Comment:
			continue
		case xml.StartElement:
			switch {
			case node.Name.Local == "metadata" || node.Name.Local == "namedview" || node.Name.Space == "http://www.inkscape.org/namespaces/inkscape":
				if err := decoder.Skip(); err != nil {
					return nil, err
				}
				continue
			case node.Name.Local == "style":
				var css string
				if err := decoder.DecodeElement(&css, &node); err != nil {
					return nil, err
				}
				for _, rule := range strings.Split(css, "}") {
					if strings.TrimSpace(rule) == "" {
						continue
					}
					selector, declarations, ok := strings.Cut(rule, "{")
					selector = strings.TrimSpace(selector)
					if !ok || !certificationClassSelector.MatchString(selector) {
						return nil, artwork.ErrSVG
					}
					classes[selector[1:]] += declarations + ";"
				}
				continue
			}

			hasViewBox := false
			for _, attr := range node.Attr {
				hasViewBox = hasViewBox || attr.Name.Local == "viewBox"
			}
			var classStyle, inlineStyle string
			attrs := node.Attr[:0]
			for _, attr := range node.Attr {
				name := attr.Name.Local
				switch {
				case attr.Name.Space == "xmlns" || name == "xmlns":
					continue
				case node.Name.Local == "svg" && hasViewBox && (name == "width" || name == "height"):
					continue
				case name == "class":
					for _, class := range strings.Fields(attr.Value) {
						classStyle += classes[class]
					}
				case name == "style":
					inlineStyle = attr.Value
				default:
					attrs = append(attrs, xml.Attr{Name: xml.Name{Local: name}, Value: attr.Value})
				}
			}
			if style := classStyle + inlineStyle; style != "" {
				attrs = append(attrs, xml.Attr{Name: xml.Name{Local: "style"}, Value: style})
			}
			token = xml.StartElement{Name: xml.Name{Local: node.Name.Local}, Attr: attrs}
		case xml.EndElement:
			token = xml.EndElement{Name: xml.Name{Local: node.Name.Local}}
		}
		if err := encoder.EncodeToken(token); err != nil {
			return nil, err
		}
	}
	if err := encoder.Flush(); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

func certificationWidth(img image.Image, height int) int {
	bounds := img.Bounds()
	return max(1, (height*bounds.Dx()+bounds.Dy()-1)/bounds.Dy())
}

func paintCertification(dst *image.RGBA, badge image.Image, rect image.Rectangle) {
	if rect.Empty() {
		return
	}
	height := max(1, min(rect.Dy(), rect.Dx()*badge.Bounds().Dy()/badge.Bounds().Dx()))
	width := certificationWidth(badge, height)
	x, y := rect.Min.X+(rect.Dx()-width)/2, rect.Min.Y+(rect.Dy()-height)/2
	xdraw.CatmullRom.Scale(dst, image.Rect(x, y, x+width, y+height), badge, badge.Bounds(), draw.Over, nil)
}
