package egress

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"golang.org/x/net/proxy"
)

// DialContext opens a socket with cancellation.
type DialContext = func(context.Context, string, string) (net.Conn, error)

// TCPDialer constructs the socket dial hook used by HTTP transports and
// direct NNTP address racing. Route selection happens before calling it.
func TCPDialer(timeout, keepAlive time.Duration) DialContext {
	d := &net.Dialer{Timeout: timeout, KeepAlive: keepAlive}
	return d.DialContext
}

// Dial opens an NNTP connection using the live route.
func Dial(ctx context.Context, network, addr string) (net.Conn, error) {
	return DialUsenet(ctx, network, addr, TCPDialer(0, 30*time.Second), nil)
}

// DialUsenet selects the proxy before the direct dialer can resolve addr.
// wrapProxy applies the pool's socket budget to its proxy connection;
// direct already budgets the individual sockets in its address race.
func DialUsenet(ctx context.Context, network, addr string, direct DialContext, wrapProxy func(DialContext) DialContext) (net.Conn, error) {
	proxy, err := Current().nntpProxy(addr)
	if err != nil {
		return nil, err
	}
	if proxy == nil {
		return direct(ctx, network, addr)
	}
	if host, _, err := net.SplitHostPort(addr); err == nil {
		LogProxyDNS(CapUsenet, host)
	}
	var dial DialContext = func(ctx context.Context, _, addr string) (net.Conn, error) {
		switch proxy.Scheme {
		case "socks5", "socks5h":
			return dialSOCKS(ctx, proxy, addr)
		case "http", "https":
			return dialHTTPConnect(ctx, proxy, addr)
		default:
			return nil, ErrNotConfigured
		}
	}
	if wrapProxy != nil {
		dial = wrapProxy(dial)
	}
	return dial(ctx, network, addr)
}

func dialSOCKS(ctx context.Context, proxyURL *url.URL, addr string) (net.Conn, error) {
	// A direct dialer reaches the proxy itself. FromURL's error can echo
	// the URL, so it is replaced before it can include a password.
	d, err := proxy.FromURL(proxyURL, &net.Dialer{})
	if err != nil {
		return nil, ErrNotConfigured
	}
	cd, ok := d.(proxy.ContextDialer)
	if !ok {
		return nil, errors.New("outbound proxy does not support cancellable connections")
	}
	c, err := cd.DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, scrub(err, proxyURL)
	}
	return c, nil
}

func dialHTTPConnect(ctx context.Context, proxyURL *url.URL, addr string) (net.Conn, error) {
	host := proxyURL.Hostname()
	port := proxyURL.Port()
	if port == "" {
		port = "80"
		if proxyURL.Scheme == "https" {
			port = "443"
		}
	}
	var d net.Dialer
	conn, err := d.DialContext(ctx, "tcp", net.JoinHostPort(host, port))
	if err != nil {
		return nil, scrub(err, proxyURL)
	}
	if proxyURL.Scheme == "https" {
		tc := tls.Client(conn, &tls.Config{ServerName: host, MinVersion: tls.VersionTLS12})
		if err := tc.HandshakeContext(ctx); err != nil {
			conn.Close()
			return nil, scrub(err, proxyURL)
		}
		conn = tc
	}
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	fail := func(err error) (net.Conn, error) {
		stop()
		conn.Close()
		return nil, scrub(err, proxyURL)
	}
	req := &http.Request{
		Method: http.MethodConnect,
		URL:    &url.URL{Opaque: addr},
		Host:   addr,
		Header: make(http.Header),
	}
	if proxyURL.User != nil {
		password, _ := proxyURL.User.Password()
		cred := base64.StdEncoding.EncodeToString([]byte(proxyURL.User.Username() + ":" + password))
		req.Header.Set("Proxy-Authorization", "Basic "+cred)
	}
	if err := req.Write(conn); err != nil {
		return fail(err)
	}
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, req)
	if err != nil {
		return fail(err)
	}
	if resp.Body != nil {
		resp.Body.Close()
	}
	if resp.StatusCode != http.StatusOK {
		return fail(fmt.Errorf("outbound proxy refused the tunnel (%d)", resp.StatusCode))
	}
	stop()
	return &readerConn{Conn: conn, r: br}, nil
}

// readerConn keeps bytes ReadResponse buffered past the tunnel response.
type readerConn struct {
	net.Conn
	r *bufio.Reader
}

func (c *readerConn) Read(p []byte) (int, error) { return c.r.Read(p) }

// scrub drops a proxy URL or password if a dial error included one.
func scrub(err error, proxyURL *url.URL) error {
	if err == nil || proxyURL == nil {
		return err
	}
	msg := err.Error()
	if proxyURL.User != nil {
		password, _ := proxyURL.User.Password()
		if password != "" {
			msg = strings.ReplaceAll(msg, password, "xxxxx")
		}
		if user := proxyURL.User.Username(); user != "" {
			msg = strings.ReplaceAll(msg, user, "xxxxx")
		}
	}
	redacted := proxyURL.Redacted()
	msg = strings.ReplaceAll(msg, proxyURL.String(), redacted)
	if msg == err.Error() {
		return err
	}
	return errors.New(msg)
}

// DialPluginTCP selects the plugin proxy using the approved address, then
// passes only the already checked numeric destination to the dialer or proxy.
func DialPluginTCP(ctx context.Context, address, pinned string) (net.Conn, error) {
	target := &url.URL{Scheme: "https", Host: address}
	gateway, err := ProxyFunc(CapPlugins)((&http.Request{URL: target}).WithContext(ctx))
	if err != nil {
		return nil, err
	}
	if gateway == nil {
		return (&net.Dialer{}).DialContext(ctx, "tcp", pinned)
	}
	switch gateway.Scheme {
	case "socks5", "socks5h":
		return dialSOCKS(ctx, gateway, pinned)
	case "http", "https":
		return dialHTTPConnect(ctx, gateway, pinned)
	default:
		return nil, ErrNotConfigured
	}
}
