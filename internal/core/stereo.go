package core

import (
	"context"
	"fmt"
)

var ErrThreeDRequired = fmt.Errorf("%w: this profile requires 3D", ErrStereoRequiresVersion)
var ErrStereoVideoEncode = fmt.Errorf("%w: 3D video must play without video conversion", ErrNotAvailable)

var ErrStereoRequiresVersion = fmt.Errorf("%w: 3D copies require Play Version", ErrNotAvailable)

type automaticVersionKey struct{}

// WithAutomaticVersion marks a concrete release selected on the viewer's
// behalf, such as a remembered Auto source or an automatic disc offer.
func WithAutomaticVersion(ctx context.Context) context.Context {
	return context.WithValue(ctx, automaticVersionKey{}, true)
}

func AutomaticVersion(ctx context.Context) bool {
	v, _ := ctx.Value(automaticVersionKey{}).(bool)
	return v
}
