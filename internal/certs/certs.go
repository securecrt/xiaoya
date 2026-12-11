// Package certs embeds an up-to-date Mozilla CA bundle so TLS works on
// old embedded rootfs images (such as Rokid Buildroot 2019).
package certs

import (
	"crypto/x509"
	_ "embed"
	"sync"
)

//go:embed ca-certificates.crt
var caBundle []byte

var (
	poolOnce sync.Once
	pool     *x509.CertPool
)

// RootCAs returns an x509.CertPool populated from the embedded CA bundle,
// falling back to the host system pool if parsing fails. The pool is
// parsed once and shared: re-parsing ~140 certs on every dial cost
// ~18ms of A53 CPU per connection for no benefit.
func RootCAs() *x509.CertPool {
	poolOnce.Do(func() {
		p := x509.NewCertPool()
		if len(caBundle) > 0 && p.AppendCertsFromPEM(caBundle) {
			pool = p
			return
		}
		if sysPool, err := x509.SystemCertPool(); err == nil && sysPool != nil {
			pool = sysPool
			return
		}
		pool = p
	})
	return pool
}
