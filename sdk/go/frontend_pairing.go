package etherplugin

import (
	"context"
	"errors"
	"net/http"
	"time"
)

const HeaderPairingToken = "X-Ether-Pairing-Token"

type pairingTokenKey struct{}

func setPairingHeader(ctx context.Context, request *http.Request) {
	if token, _ := ctx.Value(pairingTokenKey{}).(string); token != "" {
		request.Header.Set(HeaderPairingToken, token)
	}
}

type FrontendPairingDevice struct {
	DeviceID   string `json:"deviceId"`
	DeviceName string `json:"deviceName,omitempty"`
	Client     string `json:"client,omitempty"`
	Version    string `json:"version,omitempty"`
}

type FrontendPairingStart struct {
	Code      string    `json:"code"`
	Secret    string    `json:"secret"`
	ExpiresAt time.Time `json:"expiresAt"`
}

type FrontendPairingPoll struct {
	Status string `json:"status"`
	Token  string `json:"token,omitempty"`
}

type FrontendPairingGrant struct {
	Token string `json:"token"`
}

type FrontendPairingHost interface {
	QuickConnectInitiate(context.Context, FrontendPairingDevice) (FrontendPairingStart, error)
	QuickConnectPoll(context.Context, string) (FrontendPairingPoll, error)
	ExchangeCode(context.Context, string) (FrontendPairingGrant, error)
}

var errPairingUnavailable = errors.New("ether plugin: pairing is unavailable outside a frontend pairing request")

func (c *Context) pairingHost() (FrontendPairingHost, bool) {
	if headerValue(c.Headers, HeaderPairingToken) == "" {
		return nil, false
	}
	host, ok := c.Ether.(FrontendPairingHost)
	return host, ok
}

func (c *Context) QuickConnectInitiate(device FrontendPairingDevice) (FrontendPairingStart, error) {
	if host, ok := c.pairingHost(); ok {
		return host.QuickConnectInitiate(c.Context, device)
	}
	return FrontendPairingStart{}, errPairingUnavailable
}

func (c *Context) QuickConnectPoll(secret string) (FrontendPairingPoll, error) {
	if host, ok := c.pairingHost(); ok {
		return host.QuickConnectPoll(c.Context, secret)
	}
	return FrontendPairingPoll{}, errPairingUnavailable
}

func (c *Context) ExchangeCode(code string) (FrontendPairingGrant, error) {
	if host, ok := c.pairingHost(); ok {
		return host.ExchangeCode(c.Context, code)
	}
	return FrontendPairingGrant{}, errPairingUnavailable
}

func (c *RemoteHostClient) QuickConnectInitiate(ctx context.Context, device FrontendPairingDevice) (FrontendPairingStart, error) {
	var result FrontendPairingStart
	_, err := c.callJSON(ctx, http.MethodPost, "/ether/plugin-host/frontend/pairing/frontend.quickConnect.initiate", device, &result, false)
	return result, err
}

func (c *RemoteHostClient) QuickConnectPoll(ctx context.Context, secret string) (FrontendPairingPoll, error) {
	var result FrontendPairingPoll
	_, err := c.callJSON(ctx, http.MethodPost, "/ether/plugin-host/frontend/pairing/frontend.quickConnect.poll", secret, &result, false)
	return result, err
}

func (c *RemoteHostClient) ExchangeCode(ctx context.Context, code string) (FrontendPairingGrant, error) {
	var result FrontendPairingGrant
	_, err := c.callJSON(ctx, http.MethodPost, "/ether/plugin-host/frontend/pairing/frontend.exchangeCode", code, &result, false)
	return result, err
}
