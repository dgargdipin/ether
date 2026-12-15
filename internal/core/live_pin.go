package core

import (
	"context"
	"errors"
)

var (
	ErrLivePINSetup     = errors.New("create a profile PIN to watch")
	ErrLivePINRequired  = errors.New("enter your profile PIN to watch")
	ErrLivePINIncorrect = errors.New("the profile PIN is incorrect")
)

func LivePINCode(err error) string {
	switch {
	case errors.Is(err, ErrLivePINSetup):
		return "profile_pin_setup"
	case errors.Is(err, ErrLivePINRequired):
		return "profile_pin_required"
	case errors.Is(err, ErrLivePINIncorrect):
		return "profile_pin_incorrect"
	}
	return ""
}

type livePINKey struct{}

type LivePIN struct {
	PIN    string `json:"pin"`
	Create bool   `json:"createPin"`
	Device string `json:"-"`
}

func WithLivePIN(ctx context.Context, pin LivePIN) context.Context {
	return context.WithValue(ctx, livePINKey{}, pin)
}

func RequestedLivePIN(ctx context.Context) LivePIN {
	pin, _ := ctx.Value(livePINKey{}).(LivePIN)
	return pin
}
