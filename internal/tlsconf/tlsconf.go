// Package tlsconf has the only TLS settings that this program connects with.
package tlsconf

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
)

// New returns the configuration to connect to host. A nil roots means the
// system's authorities. The certificate is always verified; skipName accepts
// one that was issued for another name, and requires roots.
func New(host string, roots *x509.CertPool, skipName bool) (*tls.Config, error) {
	cfg := &tls.Config{ServerName: host, RootCAs: roots, MinVersion: tls.VersionTLS12}
	if !skipName {
		return cfg, nil
	}
	if roots == nil {
		return nil, errors.New("the host name check can only be turned off together with a CA file")
	}
	// crypto/tls cannot turn off only the name check. InsecureSkipVerify turns
	// off its whole verification, and VerifyConnection, which runs on every
	// handshake, does the same verification again without the name.
	cfg.InsecureSkipVerify = true
	cfg.VerifyConnection = func(cs tls.ConnectionState) error {
		if len(cs.PeerCertificates) == 0 {
			return errors.New("the server sent no certificate")
		}
		opts := x509.VerifyOptions{
			Roots:         roots,
			Intermediates: x509.NewCertPool(),
			KeyUsages:     []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		}
		for _, cert := range cs.PeerCertificates[1:] {
			opts.Intermediates.AddCert(cert)
		}
		if _, err := cs.PeerCertificates[0].Verify(opts); err != nil {
			return &tls.CertificateVerificationError{UnverifiedCertificates: cs.PeerCertificates, Err: err}
		}
		return nil
	}
	return cfg, nil
}
