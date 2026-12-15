package app

import (
	"context"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/safety"
)

// Parents of a Kids account. The owner links viewers as a kid's parents on
// the kid's Limits page; a parent then changes the kid's watch time,
// bedtime and messages from their own account page (see my_kids.go).
//
// Rules: only a Kids account has parents, a viewer is never its own
// parent, a Kids account is never a parent, and the owner is never a
// parent (the owner has the console). Links are kept while the Kids
// account is off but grant nothing then: every parent action checks the
// kid's derived kids state again (parentKid).

// viewerRef names one viewer on a viewer page.
type viewerRef struct {
	ID   int64  `json:"id"`
	Name string `json:"name"`
}

// parentRuleError is a parent link the rules refuse; its text is shown.
type parentRuleError struct{ msg string }

func (e parentRuleError) Error() string { return e.msg }

// isKidsAccount reports whether viewerID is a Kids account now.
func (a *App) isKidsAccount(ctx context.Context, viewerID int64) (bool, error) {
	_, _, st, err := a.kidsStatusOf(ctx, viewerID)
	if err != nil {
		return false, err
	}
	return st.State == kidsStateKids, nil
}

// setParents replaces kidID's parents after checking the rules. Removing a
// parent always works, so the owner can clear links a Kids account that
// was turned off still keeps; adding one needs the Kids account on.
func (a *App) setParents(ctx context.Context, kidID int64, parents []int64, groupIDs *[]string) error {
	kid, _, st, err := a.kidsStatusOf(ctx, kidID)
	if err != nil {
		return err
	}
	if kid.IsOwner {
		return parentRuleError{"The owner can't have parents."}
	}
	parents = slices.Clone(parents)
	slices.Sort(parents)
	parents = slices.Compact(parents)
	groupCount := 0
	if groupIDs != nil {
		groups := slices.Clone(*groupIDs)
		slices.Sort(groups)
		groups = slices.Compact(groups)
		groupIDs = &groups
		groupCount = len(groups)
		if groupCount > 0 && st.State != kidsStateKids {
			return parentRuleError{"Only a Kids account can have parents."}
		}
	}
	if len(parents)+groupCount > safety.MaxParents {
		return parentRuleError{"Choose at most 8 parents."}
	}
	current, err := a.safety.ParentsOf(ctx, kidID)
	if err != nil {
		return err
	}
	for _, id := range parents {
		if slices.Contains(current, id) {
			continue
		}
		if st.State != kidsStateKids {
			return parentRuleError{"Only a Kids account can have parents."}
		}
		if id == kidID {
			return parentRuleError{"A viewer can't be their own parent."}
		}
		parent, err := a.users.ActiveUser(ctx, id)
		if err != nil || parent == nil {
			return parentRuleError{"That parent isn't a viewer on this server."}
		}
		if parent.IsOwner {
			return parentRuleError{"The owner can't be a parent: the owner already has the console."}
		}
		if kids, err := a.isKidsAccount(ctx, id); err != nil {
			return err
		} else if kids {
			return parentRuleError{"A Kids account can't be a parent."}
		}
	}
	return a.safety.SetParents(ctx, kidID, parents, groupIDs, time.Now())
}

// viewerRefs names ids, skipping viewers that are gone.
func (a *App) viewerRefs(ctx context.Context, ids []int64) []viewerRef {
	out := make([]viewerRef, 0, len(ids))
	for _, id := range ids {
		if u, err := a.users.ActiveUser(ctx, id); err == nil && u != nil {
			out = append(out, viewerRef{ID: id, Name: viewerDisplayName(u)})
		}
	}
	return out
}

// parentKid is the kid parentID may manage now, with its policy: a linked
// kid that is a Kids account, by a parent that is neither the owner nor a
// Kids account. Anything else, a missing viewer included, is
// core.ErrNotFound, so a parent learns nothing about other viewers.
func (a *App) parentKid(ctx context.Context, parentID, kidID int64) (*core.User, safety.Policy, error) {
	if a.safety == nil || a.users == nil || parentID <= 0 || kidID <= 0 || parentID == kidID {
		return nil, safety.Policy{}, core.ErrNotFound
	}
	linked, err := a.safety.IsParent(ctx, parentID, kidID)
	if err != nil {
		return nil, safety.Policy{}, err
	}
	if !linked {
		return nil, safety.Policy{}, core.ErrNotFound
	}
	parent, err := a.users.ActiveUser(ctx, parentID)
	if err != nil || parent == nil || parent.IsOwner {
		return nil, safety.Policy{}, core.ErrNotFound
	}
	kid, err := a.users.ActiveUser(ctx, kidID)
	if err != nil || kid == nil || kid.IsOwner {
		return nil, safety.Policy{}, core.ErrNotFound
	}
	parentPolicy, err := a.safety.FreshPolicy(ctx, parentID)
	if err != nil {
		return nil, safety.Policy{}, err
	}
	p, err := a.safety.FreshPolicy(ctx, kidID)
	if err != nil {
		return nil, safety.Policy{}, err
	}
	if parentPolicy.KidProfile || !p.KidProfile {
		return nil, safety.Policy{}, core.ErrNotFound
	}
	return kid, p, nil
}
