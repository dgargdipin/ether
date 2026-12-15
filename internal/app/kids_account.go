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
	u, p, _, err := a.kidsStatusOf(ctx, id)
	if err != nil {
		return nil, err
	}
	if u.IsOwner {
		return nil, errKidsOwner
	}
	if age == "" {
		age = p.KidsAge
	}
	age = safety.NormalizeKidsAge(age)
	previous := p.KidsAge
	warnings := p.LimitWarnings
	changes := safety.ApplyKidsDefaults(&p, previous, age)
	p.LimitWarnings = warnings
	p.KidProfile = true
	if p.Timezone == "" && strings.TrimSpace(timezone) != "" {
		if _, err := time.LoadLocation(timezone); err == nil {
			p.Timezone = timezone
		}
	}
	if err := p.Validate(); err != nil {
		return nil, err
	}
	if rating := safety.KidsRating(u.MaxContentRating, previous, age); rating != u.MaxContentRating {
		u.MaxContentRating = rating
		if err := a.users.UpdateUser(ctx, *u); err != nil {
			return nil, err
		}
		changes = append(changes, "rating")
	}
	return changes, a.safety.Put(ctx, id, p)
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
