package app

import (
	"context"
	"errors"

	"github.com/braedonsaunders/ether/internal/diagnostics"
	"github.com/braedonsaunders/ether/internal/frontend"
)

type frontendClientDiagnostics struct{ recorder *diagnostics.Recorder }

func (d frontendClientDiagnostics) ClientReportPolicy() frontend.ClientReportPolicy {
	return frontend.ClientReportPolicy{
		Available:   d.recorder.ClientReportsAvailable(),
		MaxBytes:    diagnostics.ClientMaxBytes,
		MinInterval: diagnostics.ClientMinInterval,
	}
}

func (d frontendClientDiagnostics) RecordClient(ctx context.Context, submission frontend.ClientReportSubmission) (frontend.ClientReportReceipt, error) {
	receipt, err := d.recorder.RecordClient(ctx, diagnostics.ClientSubmission(submission))
	var limited diagnostics.ClientRateLimit
	switch {
	case errors.As(err, &limited):
		err = frontend.ClientReportRateLimit(limited)
	case errors.Is(err, diagnostics.ErrInvalidClientReport):
		err = frontend.ErrInvalidClientReport
	case errors.Is(err, diagnostics.ErrNotFound):
		err = frontend.ErrClientReportsUnavailable
	}
	return frontend.ClientReportReceipt(receipt), err
}
