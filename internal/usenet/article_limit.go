package usenet

import (
	"context"
	"errors"

	"github.com/braedonsaunders/ether/internal/yenc"
)

// ErrArticleDecodeLimit means an article exceeded the caller's reserved bytes.
var ErrArticleDecodeLimit = errors.New("article exceeds available bytes")

type articleLimitKey struct{}

// WithArticleDecodeLimit caps the decoded payload of a BODY for a caller
// that has reserved bytes before the fetch. A nonpositive limit uses the
// provider's usual maximum.
func WithArticleDecodeLimit(ctx context.Context, limit int64) context.Context {
	return context.WithValue(ctx, articleLimitKey{}, limit)
}

func articleDecodeLimit(ctx context.Context) int64 {
	n, _ := ctx.Value(articleLimitKey{}).(int64)
	return n
}

func articleDecodeSize(configured, limit int64) int64 {
	if limit > 0 {
		return min(configured, limit)
	}
	return configured
}

func articleDecodeError(err error, configured, limit int64) error {
	if limit > 0 && limit < configured && errors.Is(err, yenc.ErrTooLarge) {
		return ErrArticleDecodeLimit
	}
	return err
}
