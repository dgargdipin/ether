package artwork

import (
	"context"
	"fmt"

	kitimages "github.com/braedonsaunders/ether/internal/frontend/kit/images"
)

// Variant stores a transform of already-authorized bytes in the shared memory
// and disk cache. The digest keeps changed source bytes out of older variants.
func (im *Images) Variant(ctx context.Context, data []byte, contentType, transform string, render func(context.Context) ([]byte, string, error)) ([]byte, string, error) {
	if kitimages.NoStore(ctx) {
		return render(ctx)
	}
	// A cache entry noted for this request has its digest already.
	sum := kitimages.SumFor(ctx, data)
	key := fmt.Sprintf("image-variant-v1/%x/%s/%s", sum, contentType, transform)
	return im.get(im.variantContext(ctx, sum), key, render)
}
