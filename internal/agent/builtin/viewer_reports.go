package builtin

import (
	"context"

	"github.com/braedonsaunders/ether/internal/agent/tools"
	"github.com/braedonsaunders/ether/internal/problems"
)

func viewerReportTools(svc *problems.Service) []tools.Tool {
	return []tools.Tool{
		tool(tools.Tool{
			Name: "viewer_reports", Title: "Viewer reports", ReadOnly: true, OpenWorld: true,
			Description: "List open viewer reports from Problems, or read a single viewer report with reasons and notes by problem ID.",
			InputSchema: schema(map[string]any{
				"problemId": pString("Optional problem ID from the list", 100),
				"cursor":    pString("Optional cursor from the previous page", 160),
			}),
			Execute: func(ctx context.Context, _ tools.Principal, in map[string]any) (tools.Result, error) {
				id, err := optStr(in, "problemId", 100)
				if err != nil {
					return tools.Result{}, err
				}
				if id != "" {
					report, err := svc.Get(ctx, id)
					if err != nil || report.Type != problems.TypeViewerRelease {
						return tools.Result{}, tools.Userf("Viewer report not found.")
					}
					return tools.Result{Data: map[string]any{"report": report}}, nil
				}
				cursor, err := optStr(in, "cursor", 160)
				if err != nil {
					return tools.Result{}, err
				}
				page, err := svc.List(ctx, problems.Query{Type: problems.TypeViewerRelease, Limit: 20, Cursor: cursor})
				return tools.Result{Data: map[string]any{"items": page.Items, "nextCursor": page.NextCursor}}, err
			},
		}),
		tool(tools.Tool{
			Name: "viewer_report_review", Title: "Review a viewer report", Destructive: true, OpenWorld: true,
			Description: "Propose blocking the release in a viewer report or dismissing the report. Blocking also tries to switch current streams and clears saved bytes when safe.",
			InputSchema: schema(map[string]any{
				"problemId": pString("Problem ID from viewer_reports", 100),
				"action":    pEnum("How to close the report", "block", "dismiss"),
			}, "problemId", "action"),
			Execute: func(ctx context.Context, _ tools.Principal, in map[string]any) (tools.Result, error) {
				id, err := reqStr(in, "problemId", 100)
				if err != nil {
					return tools.Result{}, err
				}
				action, err := reqStr(in, "action", 16)
				if err != nil || (action != "block" && action != "dismiss") {
					return tools.Result{}, tools.Userf("Choose block or dismiss.")
				}
				p, err := svc.Get(ctx, id)
				if err != nil || p.Type != problems.TypeViewerRelease || p.Status != problems.StatusOpen {
					return tools.Result{}, tools.Userf("Open viewer report not found.")
				}
				label := "Dismiss viewer report"
				if action == "block" {
					label = "Block release"
				}
				return propose(label, label+" for "+truncate(p.Subject.Name, 160)+".", nil,
					map[string]any{"problemId": id, "action": action},
					func(ctx context.Context) (tools.Result, error) {
						var err error
						if action == "block" {
							err = svc.RunAction(ctx, id, problems.ActionBlockRelease)
						} else {
							err = svc.Resolve(ctx, id)
						}
						return tools.Result{Data: map[string]any{"problemId": id, "action": action}}, err
					}), nil
			},
		}),
	}
}
