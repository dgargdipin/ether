package frontend

import "context"

// HomeSourceIssue comes from the source adapter that observed a failure.
type HomeSourceIssue struct {
	PluginID string
	Name     string
	Err      error
}

type homeSourceReporterKey struct{}

func WithHomeSourceReporter(ctx context.Context, report func(HomeSourceIssue)) context.Context {
	return context.WithValue(ctx, homeSourceReporterKey{}, report)
}

// ReportHomeSourceFailure is for an external source failure already
// identified by its adapter. It does not classify errors from page reads.
func ReportHomeSourceFailure(ctx context.Context, issue HomeSourceIssue) {
	ReportHomeWorkPending(ctx)
	if report, _ := ctx.Value(homeSourceReporterKey{}).(func(HomeSourceIssue)); report != nil {
		report(issue)
	}
}
