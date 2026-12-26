package app

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/safety"
)

const (
	kidsStateKids = "kids"
	kidsStateOff  = "off"
)

type kidsStatus struct {
	State string `json:"state"`
	Age   string `json:"age"`
}

var errKidsOwner = errors.New("the owner cannot be a kids account")

func (a *App) kidsStatusOf(ctx context.Context, id int64) (*core.User, safety.Policy, kidsStatus, error) {
	u, err := a.users.ActiveUser(ctx, id)
	if err != nil {
		return nil, safety.Policy{}, kidsStatus{}, err
	}
	if u == nil {
		return nil, safety.Policy{}, kidsStatus{}, core.ErrNotFound
	}
	p := a.safety.Get(id)
	status := kidsStatus{State: kidsStateOff, Age: safety.NormalizeKidsAge(p.KidsAge)}
	if p.KidProfile && !u.IsOwner {
		status.State = kidsStateKids
	}
	return u, p, status, nil
}

func (a *App) enableKids(ctx context.Context, id int64, age, timezone string) ([]string, error) {
	return a.setKidsAge(ctx, id, age, timezone, false)
}

func (a *App) setKidsAge(ctx context.Context, id int64, age, timezone string, requireKid bool) ([]string, error) {
	u, err := a.users.ActiveUser(ctx, id)
	if err != nil {
		return nil, err
	}
	if u == nil {
		return nil, core.ErrNotFound
	}
	if u.IsOwner {
		return nil, errKidsOwner
	}
	current, err := a.safety.FreshPolicy(ctx, id)
	if err != nil {
		return nil, err
	}
	if requireKid && !current.KidProfile {
		return nil, core.ErrNotFound
	}
	if age == "" {
		age = current.KidsAge
	}
	age = safety.NormalizeKidsAge(age)
	ratingChanged := false
	if rating := safety.KidsRating(u.MaxContentRating, current.KidsAge, age); rating != u.MaxContentRating {
		if err := a.users.SetManagedViewerMaxRating(ctx, id, u.MaxContentRating, rating); err != nil {
			return nil, err
		}
		ratingChanged = true
	}
	var changes []string
	if err := a.safety.Patch(ctx, id, func(p *safety.Policy) error {
		if requireKid && !p.KidProfile {
			return core.ErrNotFound
		}
		previous, warnings := p.KidsAge, p.LimitWarnings
		changes = safety.ApplyKidsDefaults(p, previous, age)
		p.LimitWarnings = warnings
		p.KidProfile = true
		if p.Timezone == "" && strings.TrimSpace(timezone) != "" {
			if _, err := time.LoadLocation(timezone); err == nil {
				p.Timezone = timezone
			}
		}
		return nil
	}); err != nil {
		return nil, err
	}
	if ratingChanged {
		changes = append(changes, "rating")
	}
	return changes, nil
}

func (a *App) disableKids(ctx context.Context, id int64, undo bool) ([]string, error) {
	u, p, _, err := a.kidsStatusOf(ctx, id)
	if err != nil {
		return nil, err
	}
	if u.IsOwner {
		return nil, errKidsOwner
	}
	var changes []string
	if undo && p.KidProfile {
		changes = safety.ClearKidsDefaults(&p, p.KidsAge)
	}
	p.KidProfile = false
	return changes, a.safety.Put(ctx, id, p)
}
