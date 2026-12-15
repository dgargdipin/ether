package builtin

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"

	"github.com/braedonsaunders/ether/internal/agent/tools"
	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/core"
)

type curationUndo struct {
	Kind        string                  `json:"kind"`
	Page        core.PageKey            `json:"page,omitempty"`
	ViewerID    int64                   `json:"viewerId,omitempty"`
	Before      json.RawMessage         `json:"before"`
	After       string                  `json:"after"`
	Collections []CreatedPageCollection `json:"collections,omitempty"`
}

type pageUndoState struct {
	Saved bool         `json:"saved"`
	Page  core.RowPage `json:"page"`
}

func pageState(saved bool, page core.RowPage) pageUndoState {
	if !saved {
		page = core.RowPage{}
	}
	return pageUndoState{Saved: saved, Page: page}
}

func settingFingerprint(value any) string {
	data, _ := json.Marshal(value)
	hash := sha256.Sum256(data)
	return hex.EncodeToString(hash[:])
}

func reversibleResult(result tools.Result, undo curationUndo, before, after any) tools.Result {
	undo.Before, _ = json.Marshal(before)
	undo.After = settingFingerprint(after)
	result.Undo, _ = json.Marshal(undo)
	return result
}

type viewerLanguageService interface {
	PreferredLanguages(context.Context, int64) ([]string, error)
	SetPreferredLanguages(context.Context, int64, []string) ([]string, error)
}

type pageResetAtRevision interface {
	ResetPageAt(context.Context, core.PageKey, int64) error
}

func resetPageAt(ctx context.Context, svc PageService, key core.PageKey, revision int64) error {
	if p, ok := svc.(pageResetAtRevision); ok {
		return p.ResetPageAt(ctx, key, revision)
	}
	return svc.ResetPage(ctx, key)
}

func curationUndoTool(d Deps) tools.Tool {
	return tool(tools.Tool{
		Name: "curation_undo", Title: "Undo a change", Destructive: true,
		Description: "Propose undoing an approved curation change by its original approval ID. If someone has since changed the same settings, inspect the current settings and prepare a fresh proposal instead.",
		InputSchema: schema(map[string]any{
			"approvalId": pString("Original approved change ID", 64),
		}, "approvalId"),
		Execute: func(ctx context.Context, _ tools.Principal, in map[string]any) (tools.Result, error) {
			id, err := reqStr(in, "approvalId", 64)
			if err != nil {
				return tools.Result{}, err
			}
			if d.Approvals == nil {
				return tools.Result{}, tools.Userf("Approvals are unavailable.")
			}
			a, err := d.Approvals.Approval(ctx, id)
			if err != nil {
				return tools.Result{}, err
			}
			var undo curationUndo
			if a.Status != "approved" || json.Unmarshal(a.Outcome.Undo, &undo) != nil {
				return tools.Result{}, tools.Userf("This approval has no settings to restore.")
			}
			checkAndRestore, err := prepareCurationUndo(ctx, d, undo)
			if err != nil {
				return tools.Result{}, err
			}
			return propose("Undo a change", fmt.Sprintf("Restore the settings from before: %s", a.Description), nil, in,
				func(ctx context.Context) (tools.Result, error) {
					if err := checkAndRestore(ctx); err != nil {
						return tools.Result{}, err
					}
					data := map[string]any{"undone": true, "originalApprovalId": id, "restored": undo.Kind}
					if undo.Page != "" {
						data["page"] = undo.Page
					}
					if undo.ViewerID > 0 {
						data["viewerId"] = undo.ViewerID
					}
					if cleanup, ok := d.Pages.(pageCollectionWriter); ok && len(undo.Collections) > 0 {
						deleted, kept := []string{}, []string{}
						for _, c := range undo.Collections {
							if cleanup.RemoveUnusedPageCollection(ctx, c) == nil {
								deleted = append(deleted, c.ID)
							} else {
								kept = append(kept, c.ID)
							}
						}
						data["removedCollections"], data["keptCollections"] = deleted, kept
					}
					return tools.Result{Data: data}, nil
				}), nil
		},
	})
}

func unchangedSetting(current any, expected string) error {
	if settingFingerprint(current) != expected {
		return tools.Userf("These settings have changed. Open the current settings and review them before trying again.")
	}
	return nil
}

func prepareCurationUndo(ctx context.Context, d Deps, u curationUndo) (func(context.Context) error, error) {
	const unavailable = "These settings are unavailable."
	switch u.Kind {
	case "page":
		if d.Pages == nil {
			break
		}
		var before pageUndoState
		if err := json.Unmarshal(u.Before, &before); err != nil {
			return nil, err
		}
		read := func(ctx context.Context) (core.PageDocument, error) {
			doc, err := d.Pages.PageDocument(ctx, u.Page)
			if err != nil {
				return doc, mapPageErr(err)
			}
			return doc, unchangedSetting(pageState(doc.Saved, doc.Page), u.After)
		}
		if _, err := read(ctx); err != nil {
			return nil, err
		}
		return func(ctx context.Context) error {
			cur, err := read(ctx)
			if err != nil {
				return err
			}
			if !before.Saved {
				return mapPageErr(resetPageAt(ctx, d.Pages, u.Page, cur.Page.Revision))
			}
			before.Page.Revision = cur.Page.Revision
			if u.ViewerID > 0 {
				_, err = d.Pages.SavePageVariant(ctx, before.Page, u.ViewerID)
			} else {
				_, err = d.Pages.SavePage(ctx, before.Page)
			}
			return mapPageErr(err)
		}, nil
	case "catalogue":
		if d.Viewers == nil {
			break
		}
		return restoreSetting(ctx, u, func(ctx context.Context) (catalog.ViewerRules, error) {
			return d.Viewers.CatalogRules(ctx, u.ViewerID)
		}, func(ctx context.Context, before catalog.ViewerRules) error {
			return d.Viewers.SetCatalogRules(ctx, u.ViewerID, before)
		})
	case "taste":
		if d.Viewers == nil {
			break
		}
		user, _, err := lookupViewer(ctx, d.Viewers, u.ViewerID)
		if err != nil {
			return nil, err
		}
		return restoreSetting(ctx, u, func(ctx context.Context) ([]core.TasteOverride, error) {
			return currentTasteOverrides(ctx, d.Viewers, user)
		}, func(ctx context.Context, before []core.TasteOverride) error {
			_, err := d.Viewers.SetTasteOverrides(ctx, user, before)
			return err
		})
	case "languages":
		if service, ok := d.Viewers.(viewerLanguageService); ok {
			return restoreSetting(ctx, u, func(ctx context.Context) ([]string, error) {
				return service.PreferredLanguages(ctx, u.ViewerID)
			}, func(ctx context.Context, before []string) error {
				_, err := service.SetPreferredLanguages(ctx, u.ViewerID, before)
				return err
			})
		}
	}
	return nil, tools.Userf(unavailable)
}

func restoreSetting[T any](ctx context.Context, u curationUndo, read func(context.Context) (T, error), put func(context.Context, T) error) (func(context.Context) error, error) {
	var before T
	if err := json.Unmarshal(u.Before, &before); err != nil {
		return nil, err
	}
	check := func(ctx context.Context) error {
		current, err := read(ctx)
		if err != nil {
			return err
		}
		return unchangedSetting(current, u.After)
	}
	if err := check(ctx); err != nil {
		return nil, err
	}
	return func(ctx context.Context) error {
		if err := check(ctx); err != nil {
			return err
		}
		return put(tools.WithSettingMatch(ctx, u.After), before)
	}, nil
}

func currentTasteOverrides(ctx context.Context, viewers ViewerService, user *core.User) ([]core.TasteOverride, error) {
	taste, err := viewers.Taste(ctx, user)
	if taste == nil || err != nil {
		return nil, err
	}
	return taste.Overrides, nil
}

// withSettingMatch freezes the reviewed settings across a restart or approval
// delay. The app also passes the fingerprint to the console handler.
func withSettingMatch(in map[string]any, current any) (map[string]any, string, error) {
	match := settingFingerprint(current)
	if expected, _ := in["expectedSettings"].(string); expected != "" {
		if err := unchangedSetting(current, expected); err != nil {
			return nil, "", err
		}
	}
	replay := cloneMap(in)
	replay["expectedSettings"] = match
	return replay, match, nil
}
