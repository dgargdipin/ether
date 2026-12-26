package etherplugin

import (
	"context"
	"encoding/json"
	"io"
	"time"
)

// TCPPermission declares exact hosted TCP destinations. Use "operator" for
// addresses entered by the owner; the two setting keys supply TLS options.
type TCPPermission struct {
	Playback        bool     `json:"playback,omitempty"`
	Destinations    []string `json:"destinations"`
	CASetting       string   `json:"caSetting,omitempty"`
	InsecureSetting string   `json:"insecureSetting,omitempty"`
}

// HostedTCPCall adapts a raw WASM guest's ether.host_call binding.
// The Go HTTP and tunnel sidecar clients do not expose this host service.
type HostedTCPCall func(ctx context.Context, method string, args []any, result any) error

// HostedConn owns one socket for the current hosted request.
type HostedConn struct {
	call HostedTCPCall
	id   int
}

func DialTCP(ctx context.Context, call HostedTCPCall, address string, implicitTLS bool) (*HostedConn, error) {
	conn := &HostedConn{call: call}
	err := call(ctx, "tcp.dial", []any{address, implicitTLS}, &conn.id)
	if err != nil {
		return nil, err
	}
	return conn, nil
}

func (c *HostedConn) StartTLS(ctx context.Context) error {
	return c.call(ctx, "tcp.startTLS", []any{c.id}, nil)
}

func (c *HostedConn) Read(ctx context.Context, p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	// A JSON string decodes from base64 when the destination is a byte slice.
	var chunk []byte
	err := c.call(ctx, "tcp.read", []any{c.id, min(len(p), 32<<10)}, &chunk)
	if err != nil {
		return 0, err
	}
	if len(chunk) == 0 {
		return 0, io.EOF
	}
	return copy(p, chunk), nil
}

func (c *HostedConn) Write(ctx context.Context, p []byte) (int, error) {
	var total int
	for total < len(p) {
		chunk := p[total:min(len(p), total+32<<10)]
		var n int
		if err := c.call(ctx, "tcp.write", []any{c.id, chunk}, &n); err != nil {
			return total, err
		}
		total += n
		if n != len(chunk) {
			return total, io.ErrShortWrite
		}
	}
	return total, nil
}

func (c *HostedConn) Deadlines(ctx context.Context, read, write time.Duration) error {
	return c.call(ctx, "tcp.deadlines", []any{c.id, read.Milliseconds(), write.Milliseconds()}, nil)
}

func (c *HostedConn) Close(ctx context.Context) error {
	return c.call(ctx, "tcp.close", []any{c.id}, nil)
}

// RawHostedTCP adapts a binding that uses the raw host ABI's JSON arguments
// and JSON response. The binding must return host faults as errors.
func RawHostedTCP(binding func(context.Context, string, json.RawMessage) (json.RawMessage, error)) HostedTCPCall {
	return func(ctx context.Context, method string, args []any, result any) error {
		body, err := json.Marshal(args)
		if err != nil {
			return err
		}
		answer, err := binding(ctx, method, body)
		if err != nil || result == nil {
			return err
		}
		return json.Unmarshal(answer, result)
	}
}
