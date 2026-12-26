package app

import (
	"context"
	"encoding/json"
	"net"
	"net/url"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/agent/tools"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/diagnostics"
)

func (a *App) clientDiagnosticSourceNames() []string {
	cfg := a.cfg.Read()
	seen := make(map[string]struct{})
	var names []string
	add := func(values ...string) {
		for _, v := range values {
			v = strings.ToLower(strings.TrimSpace(v))
			if _, ok := seen[v]; ok || v == "" {
				continue
			}
			seen[v] = struct{}{}
			names = append(names, v)
		}
	}
	addURL := func(raw string) {
		u, err := url.Parse(raw)
		if err == nil {
			add(u.Hostname())
		}
	}
	for _, ix := range cfg.Indexers {
		add(ix.Name, ix.ID, ix.Definition, ix.Plugin)
		addURL(ix.URL)
	}
	if a.indexers != nil {
		for _, client := range a.indexers.Clients() {
			ix := client.Config()
			add(ix.Name, ix.ID, ix.Definition, ix.Plugin)
			addURL(ix.URL)
		}
	}
	for _, p := range cfg.Usenet.Providers {
		add(p.Name, p.ID, p.Backbone)
		host, _, err := net.SplitHostPort(p.Host)
		if err != nil {
			host = p.Host
		}
		add(strings.Trim(host, "[]"))
	}
	defaultURLs := config.EnvDebridDefaultURLs()
	for _, p := range cfg.Debrid.Providers {
		add(p.Name, p.ID, p.Kind)
		addURL(p.BaseURL)
		if info, ok := debrid.LookupKind(p.Kind); ok {
			add(info.Label)
			addURL(info.DefaultBaseURL)
			addURL(info.TokenURL)
		}
		addURL(defaultURLs[p.Kind].URL)
	}
	return names
}

func (a *App) checkClientDiagnosticRate(ctx context.Context, device string, at time.Time) error {
	if svc := a.problemsService(); svc != nil {
		return svc.CheckClientRate(ctx, device, at)
	}
	return diagnostics.ErrNotFound
}

func (a *App) saveClientDiagnostic(ctx context.Context, device string, view diagnostics.CaptureView, blob []byte) (diagnostics.ClientReceipt, error) {
	if svc := a.problemsService(); svc != nil {
		return svc.RecordClient(ctx, device, recordedProblemInput(view), view, blob)
	}
	return diagnostics.ClientReceipt{}, diagnostics.ErrNotFound
}

func (a *App) loadClientDiagnostic(ctx context.Context, id string) (diagnostics.CaptureView, error) {
	if svc := a.problemsService(); svc != nil {
		return svc.ClientCapture(ctx, id)
	}
	return diagnostics.CaptureView{}, diagnostics.ErrNotFound
}

func (a *App) loadClientDiagnosticArchive(ctx context.Context, id string) ([]byte, error) {
	if svc := a.problemsService(); svc != nil {
		return svc.ClientArchive(ctx, id)
	}
	return nil, diagnostics.ErrNotFound
}

func (a *App) logClientDiagnostic(ctx context.Context, receipt diagnostics.ClientReceipt, info diagnostics.ClientCaptureInfo, class, code string) {
	a.log.InfoContext(ctx, "Vela sent diagnostics", "reportId", receipt.ReportID, "viewer", info.Viewer,
		"deviceModel", info.Device, "appVersion", info.AppVersion, "errorClass", class, "errorCode", code)
}

func (a *App) clientDiagnosticsTool() tools.Tool {
	return tools.Tool{
		Name: "client_diagnostics", Title: "Diagnostics from this device",
		Description: "Read a device-sent support capture by its VD report ID from Problems. Returns the summary and recent server observations with the owner archive path.",
		Owner:       "builtin", Audience: tools.AudienceOwner, ReadOnly: true,
		InputSchema: json.RawMessage(`{"type":"object","properties":{"reportId":{"type":"string","pattern":"^VD-[23456789A-HJ-NP-Z]{4}$"}},"required":["reportId"]}`),
		Execute: func(ctx context.Context, _ tools.Principal, args map[string]any) (tools.Result, error) {
			id, _ := args["reportId"].(string)
			id = strings.ToUpper(strings.TrimSpace(id))
			if len(id) != 7 || !strings.HasPrefix(id, "VD-") {
				return tools.Result{}, tools.Userf("Enter the report ID shown in Problems.")
			}
			view, err := a.loadClientDiagnostic(ctx, id)
			if err != nil {
				return tools.Result{}, err
			}
			return tools.Result{Data: map[string]any{
				"client": view.Client, "category": view.Category, "receivedAt": view.StartedAt,
				"observations": view.Observations[max(0, len(view.Observations)-20):],
				"archivePath":  "/api/support/captures/" + url.PathEscape(id) + "/archive",
			}}, nil
		},
	}
}
