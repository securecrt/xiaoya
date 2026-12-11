// Package netutil provides shared TLS, proxy, and HTTP client construction so
// every outbound client (Gemini Live, decider, weather, search) enforces the
// exact same embedded CA bundle, TLS 1.2 floor, and proxy validation rules.
package netutil

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"golang.org/x/net/proxy"

	"xiaoya-ai/internal/certs"
)

// sharedSessionCache lets repeat dials resume TLS sessions (PSK)
// instead of paying a full handshake every wake. Tickets arrive
// during a live session, so the cache only pays off because it is
// process-wide and survives between connections.
var sharedSessionCache = tls.NewLRUClientSessionCache(32)

// TLSConfig returns a TLS client configuration backed by the embedded Mozilla
// CA bundle with TLS 1.2 as the minimum protocol version. Curve
// preferences stay classical (X25519 first): Go 1.24's default adds
// the post-quantum X25519MLKEM768 hybrid, whose key generation and
// oversized ClientHello cost real time on a Cortex-A53 for no
// benefit on this device.
func TLSConfig() *tls.Config {
	return &tls.Config{
		RootCAs:            certs.RootCAs(),
		MinVersion:         tls.VersionTLS12,
		CurvePreferences:   []tls.CurveID{tls.X25519, tls.CurveP256, tls.CurveP384},
		ClientSessionCache: sharedSessionCache,
	}
}

// --- Fast IPv4-first dialing -------------------------------------------
//
// Measured on the speaker (2026-12-11): Go's dual-stack lookup of
// generativelanguage.googleapis.com took ~850ms because the AAAA
// query through the home router DNS is pathologically slow, while
// the A query answers in 8-23ms. That single lookup was ~80% of
// the Gemini dial time. FastDialContext therefore resolves IPv4
// first (with a short cache) and only falls back to the standard
// dual-stack dial when IPv4 resolution or connection fails, so
// IPv6-only hosts still work.

type dnsEntry struct {
	ips    []net.IP
	expiry time.Time
}

var (
	dnsMu    sync.Mutex
	dnsCache = map[string]dnsEntry{}
)

const dnsCacheTTL = 2 * time.Minute

// cloneIPs deep-copies the slice and each IP so callers cannot
// mutate cached entries (net.IP is itself a slice).
func cloneIPs(ips []net.IP) []net.IP {
	out := make([]net.IP, len(ips))
	for i, ip := range ips {
		out[i] = append(net.IP(nil), ip...)
	}
	return out
}

func LookupIPv4(ctx context.Context, host string) ([]net.IP, error) {
	now := time.Now()
	dnsMu.Lock()
	if e, ok := dnsCache[host]; ok {
		if now.Before(e.expiry) && len(e.ips) > 0 {
			ips := cloneIPs(e.ips)
			dnsMu.Unlock()
			return ips, nil
		}
		delete(dnsCache, host) // expired or empty: don't keep it around
	}
	dnsMu.Unlock()
	ips, err := net.DefaultResolver.LookupIP(ctx, "ip4", host)
	if err != nil {
		return nil, err
	}
	if len(ips) == 0 {
		return nil, fmt.Errorf("netutil: no IPv4 addresses for %q", host)
	}
	dnsMu.Lock()
	// Opportunistically prune expired entries so the cache cannot
	// grow unboundedly with one-shot hostnames.
	for h, e := range dnsCache {
		if !now.Before(e.expiry) {
			delete(dnsCache, h)
		}
	}
	dnsCache[host] = dnsEntry{ips: cloneIPs(ips), expiry: now.Add(dnsCacheTTL)}
	dnsMu.Unlock()
	return cloneIPs(ips), nil
}

func InvalidateDNS(host string) {
	dnsMu.Lock()
	delete(dnsCache, host)
	dnsMu.Unlock()
}

// FastDialContext dials addr preferring a cached IPv4 resolution.
// fallback is the standard dialer used for IP literals, non-TCP
// networks, and any IPv4 failure.
func FastDialContext(base *net.Dialer) func(context.Context, string, string) (net.Conn, error) {
	if base == nil {
		base = &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 15 * time.Second}
	}
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(addr)
		// Only plain tcp/tcp4 may take the IPv4 fast path: tcp6
		// explicitly asked for IPv6, and anything else is not ours.
		if err != nil || net.ParseIP(host) != nil || (network != "tcp" && network != "tcp4") {
			return base.DialContext(ctx, network, addr)
		}
		ips, err := LookupIPv4(ctx, host)
		if err == nil {
			var lastErr error
			for _, ip := range ips {
				conn, derr := base.DialContext(ctx, "tcp4", net.JoinHostPort(ip.String(), port))
				if derr == nil {
					return conn, nil
				}
				lastErr = derr
				if ctx.Err() != nil {
					return nil, lastErr
				}
			}
			// Cached addresses may be stale; drop them and let the
			// standard resolver have the final word.
			InvalidateDNS(host)
			conn, ferr := base.DialContext(ctx, network, addr)
			if ferr != nil && lastErr != nil {
				return nil, errors.Join(lastErr, ferr)
			}
			return conn, ferr
		}
		return base.DialContext(ctx, network, addr)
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
		return nil, FastDialContext(base), nil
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
		return http.ProxyURL(u), FastDialContext(base), nil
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
	if responseHeaderTimeout <= 0 {
		responseHeaderTimeout = 15 * time.Second
	}
	return &http.Transport{
		Proxy:                 proxyFn,
		DialContext:           dialFn,
		TLSClientConfig:       TLSConfig(),
		TLSHandshakeTimeout:   dialTimeout,
		ResponseHeaderTimeout: responseHeaderTimeout,
		ExpectContinueTimeout: 1 * time.Second,
		IdleConnTimeout:       90 * time.Second,
		MaxIdleConns:          16,
		MaxIdleConnsPerHost:   4,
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
