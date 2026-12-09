package netutil

import (
	"net/http"
	"testing"
	"time"
)

func TestResolveProxyValidAndInvalid(t *testing.T) {
	// Empty proxy -> direct dial, no error.
	pfn, dfn, err := ResolveProxy("", nil)
	if err != nil || pfn != nil || dfn == nil {
		t.Fatalf("empty proxy: pfnNil=%v dfnNil=%v err=%v", pfn == nil, dfn == nil, err)
	}

	// HTTP proxy.
	pfn, _, err = ResolveProxy("http://127.0.0.1:8080", nil)
	if err != nil || pfn == nil {
		t.Fatalf("http proxy failed: pfnNil=%v err=%v", pfn == nil, err)
	}
	req, _ := http.NewRequest(http.MethodGet, "https://example.com", nil)
	u, err := pfn(req)
	if err != nil || u == nil || u.Host != "127.0.0.1:8080" {
		t.Fatalf("unexpected resolved proxy url: %v err=%v", u, err)
	}

	// SOCKS5 proxy.
	pfn, dfn, err = ResolveProxy("socks5://user:pass@127.0.0.1:1080", nil)
	if err != nil || pfn != nil || dfn == nil {
		t.Fatalf("socks5 proxy failed: pfnNil=%v dfnNil=%v err=%v", pfn == nil, dfn == nil, err)
	}

	// Unsupported scheme must fail explicitly.
	if _, _, err := ResolveProxy("ftp://127.0.0.1:21", nil); err == nil {
		t.Fatalf("expected error for unsupported proxy scheme")
	}

	// Missing host must fail explicitly.
	if _, err := NewHTTPClient("http://", time.Second, time.Second, time.Second); err == nil {
		t.Fatalf("expected error for proxy missing host")
	}
}
