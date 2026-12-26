package mediux

import "context"

// ImageRenditions carries the public API's current JPG-copy capability.
// A zero value allows only originals and the ordinary AVIF renditions.
type ImageRenditions struct {
	jpeg bool
}

func (c *Client) ImageRenditions(ctx context.Context) (ImageRenditions, error) {
	body, err := c.fetch(ctx, "/config", maxResponse)
	if err != nil {
		return ImageRenditions{}, err
	}
	config, err := decodeEnvelope[struct {
		Images struct {
			Areas struct {
				Assets struct{ JPG bool }
			}
		}
	}](body)
	if err != nil {
		return ImageRenditions{}, err
	}
	return ImageRenditions{jpeg: config.Images.Areas.Assets.JPG}, nil
}

func (p ImageRenditions) JPEGCopyURL(art Art, logo bool) string {
	if !p.jpeg || !art.WantsJPEG(logo) || !uuid.MatchString(art.ID) {
		return ""
	}
	return "https://" + ImageHost + "/assets/jpg/" + art.ID + ".jpg"
}

// OriginalArt resolves a YAML JPG alias through public asset metadata when
// the original extension was unavailable when the preview was saved.
func (c *Client) OriginalArt(ctx context.Context, art Art) (Art, error) {
	if art.JPEG && art.OriginalExtension == "" {
		meta, err := c.assetDetails(ctx, art.ID)
		if err != nil {
			return Art{}, err
		}
		art.OriginalExtension = meta.Extension
	}
	return art, nil
}
