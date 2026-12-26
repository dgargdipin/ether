package tmdb

import (
	"context"
	"net/url"
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
)

// NetworkWordmark returns a wide English or language-neutral network logo.
// An empty path means TMDB has no suitable logo.
func (c *Client) NetworkWordmark(ctx context.Context, id int) (string, error) {
	var images Images
	if err := c.getJSON(ctx, "/network/"+strconv.Itoa(id)+"/images", url.Values{}, &images); err != nil {
		return "", err
	}
	var best ImageFile
	var widest float64
	for _, logo := range images.Logos {
		if logo.ISO639 != "" && logo.ISO639 != "en" {
			continue
		}
		if logo.Height <= 0 || logo.Width <= logo.Height || !core.ValidArtworkPath(logo.FilePath) ||
			!(strings.HasSuffix(logo.FilePath, ".png") || strings.HasSuffix(logo.FilePath, ".svg")) {
			continue
		}
		aspect := float64(logo.Width) / float64(logo.Height)
		if aspect > widest || aspect == widest && logo.Width > best.Width {
			best, widest = logo, aspect
		}
	}
	return best.FilePath, nil
}
