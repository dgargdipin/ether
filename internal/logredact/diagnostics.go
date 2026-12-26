package logredact

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net"
)

// ErrorKind classifies an error without rendering text supplied by a source.
func ErrorKind(err error) string {
	switch {
	case err == nil:
		return "ok"
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	}
	var networkErr net.Error
	if errors.As(err, &networkErr) && networkErr.Timeout() {
		return "timeout"
	}
	return "failed"
}

// Fingerprint correlates records without including the source's identifier.
func Fingerprint(id string) string {
	sum := sha256.Sum256([]byte(id))
	return hex.EncodeToString(sum[:8])
}

// IndexerRef is a stable log reference even when a source ID contains its name.
func IndexerRef(id string) string {
	return "idx-" + Fingerprint(id)
}
