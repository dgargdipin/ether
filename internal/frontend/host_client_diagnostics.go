package frontend

import (
	"context"
	"errors"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// ClientDiagnostics accepts reports from authenticated client devices.
type ClientDiagnostics interface {
	ClientReportPolicy() ClientReportPolicy
	RecordClient(context.Context, ClientReportSubmission) (ClientReportReceipt, error)
}

type ClientReportPolicy struct {
	Available   bool
	MaxBytes    int64
	MinInterval time.Duration
}

type ClientReportSubmission struct {
	DeviceKey  string
	ViewerID   int64
	ViewerName string
	Credential string
	Body       []byte
}

type ClientReportReceipt struct {
	ReportID   string    `json:"reportId"`
	ReceivedAt time.Time `json:"receivedAt"`
}

var (
	ErrInvalidClientReport      = errors.New("invalid client diagnostics report")
	ErrClientReportsUnavailable = errors.New("client diagnostics unavailable")
)

type ClientReportRateLimit struct{ RetryAfter time.Duration }

func (ClientReportRateLimit) Error() string { return "client diagnostics rate limit" }

// ClientReportPolicy also supplies discovery limits for hosts without a recorder.
func (h Host) ClientReportPolicy() ClientReportPolicy {
	if h.ClientDiagnostics != nil {
		return h.ClientDiagnostics.ClientReportPolicy()
	}
	return ClientReportPolicy{
		MaxBytes:    core.ClientDiagnosticsMaxBytes,
		MinInterval: core.ClientDiagnosticsMinInterval,
	}
}
