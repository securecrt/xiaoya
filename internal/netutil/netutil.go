// Package netutil provides shared TLS, proxy, and HTTP client construction so
// every outbound client (Gemini Live, decider, weather, search) enforces the
// exact same embedded CA bundle, TLS 1.2 floor, and proxy validation rules.
package netutil

import (
	"context"
	"crypto/tls"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"golang.org/x/net/proxy"

	"xiaoya-ai/internal/certs"
)

// TLSConfig returns a TLS client configuration backed by the embedded Mozilla
// CA bundle with TLS 1.2 as the minimum protocol version.
func TLSConfig() *tls.Config {
	return &tls.Config{
		RootCAs:    certs.RootCAs(),
		MinVersion: tls.VersionTLS12,
	}
}

// ResolveProxy validates proxyURL (if non-empty) and returns the HTTP proxy
// callback and dial function to attach to an http.Transport or websocket.Dialer.
// Invalid URLs or unsupported schemes always return an explicit error.
func ResolveProxy(proxyURL string, base *net.Dialer) (
	proxyFunc func(*http.Request) (*url.URL, error),
	dialContext func(context.Context, string, string) (net.Conn, error),
	err error,
) {
	if base == nil {
		base = &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 15 * time.Second}
	}
	raw := strings.TrimSpace(proxyURL)
	if raw == "" {
		return nil, base.DialContext, nil
	}
	u, err := url.Parse(raw)
	if err != nil {
		return nil, nil, fmt.Errorf("netutil: invalid proxy_url: %w", err)
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https":
		if u.Host == "" {
			return nil, nil, fmt.Errorf("netutil: proxy_url %q missing host", raw)
		}
		return http.ProxyURL(u), base.DialContext, nil
	case "socks5", "socks5h":
		if u.Host == "" {
			return nil, nil, fmt.Errorf("netutil: socks5 proxy_url %q missing host", raw)
		}
		var auth *proxy.Auth
		if u.User != nil {
			pw, _ := u.User.Password()
			auth = &proxy.Auth{User: u.User.Username(), Password: pw}
		}
		sd, err := proxy.SOCKS5("tcp", u.Host, auth, proxy.Direct)
		if err != nil {
			return nil, nil, fmt.Errorf("netutil: invalid socks5 proxy: %w", err)
		}
		dialFn := func(ctx context.Context, network, addr string) (net.Conn, error) {
			if cd, ok := sd.(proxy.ContextDialer); ok {
				return cd.DialContext(ctx, network, addr)
			}
			return sd.Dial(network, addr)
		}
		return nil, dialFn, nil
	default:
		return nil, nil, fmt.Errorf("netutil: unsupported proxy scheme %q (use http://, https://, or socks5://)", u.Scheme)
	}
}

// NewHTTPTransport builds an http.Transport configured with the embedded CA
// bundle, timeouts, and optional proxy.
func NewHTTPTransport(proxyURL string, dialTimeout, responseHeaderTimeout time.Duration) (*http.Transport, error) {
	if dialTimeout <= 0 {
		dialTimeout = 10 * time.Second
	}
	base := &net.Dialer{Timeout: dialTimeout, KeepAlive: 15 * time.Second}
	proxyFn, dialFn, err := ResolveProxy(proxyURL, base)
	if err != nil {
		return nil, err
	}
	return &http.Transport{
		Proxy:                 proxyFn,
		DialContext:           dialFn,
		TLSClientConfig:       TLSConfig(),
		ResponseHeaderTimeout: responseHeaderTimeout,
	}, nil
}

// NewHTTPClient builds an http.Client backed by NewHTTPTransport.
func NewHTTPClient(proxyURL string, dialTimeout, responseHeaderTimeout, timeout time.Duration) (*http.Client, error) {
	tr, err := NewHTTPTransport(proxyURL, dialTimeout, responseHeaderTimeout)
	if err != nil {
		return nil, err
	}
	return &http.Client{
		Transport: tr,
		Timeout:   timeout,
	}, nil
}
