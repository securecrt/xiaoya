// Package certs embeds an up-to-date Mozilla CA bundle so TLS works on
// old embedded rootfs images (such as Rokid Buildroot 2019).
package certs

import (
	_ "embed"
	"crypto/x509"
)

//go:embed ca-certificates.crt
var caBundle []byte

// RootCAs returns an x509.CertPool populated from the embedded CA bundle,
// falling back to the host system pool if parsing fails.
func RootCAs() *x509.CertPool {
	pool := x509.NewCertPool()
	if len(caBundle) > 0 && pool.AppendCertsFromPEM(caBundle) {
		return pool
	}
	sysPool, err := x509.SystemCertPool()
	if err == nil && sysPool != nil {
		return sysPool
	}
	return pool
}
