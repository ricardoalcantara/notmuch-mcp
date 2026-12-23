package smtptest

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net"
	"testing"
	"time"
)

// Cert is a server certificate and the PEM of the authority that vouches for it.
type Cert struct {
	TLS   tls.Certificate
	CAPEM []byte
}

// Pool trusts only the certificate's authority.
func (c Cert) Pool() *x509.CertPool {
	p := x509.NewCertPool()
	p.AppendCertsFromPEM(c.CAPEM)
	return p
}

func template(cn string) *x509.Certificate {
	serial, _ := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 120))
	return &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: cn},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		BasicConstraintsValid: true,
	}
}

// SelfSigned has the shape of the certificate that Proton Mail Bridge creates
// for itself: one self-signed certificate for 127.0.0.1, which is also a CA.
func SelfSigned(t testing.TB) Cert {
	c := template("127.0.0.1")
	c.IPAddresses = []net.IP{net.ParseIP("127.0.0.1")}
	c.IsCA = true
	c.KeyUsage = x509.KeyUsageKeyEncipherment | x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign
	c.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth}
	return sign(t, c, nil)
}

// SelfSignedLeaf is the variant that Bridge creates on Windows: not a CA.
func SelfSignedLeaf(t testing.TB) Cert {
	c := template("Local mail server")
	c.IPAddresses = []net.IP{net.ParseIP("127.0.0.1")}
	c.KeyUsage = x509.KeyUsageKeyEncipherment | x509.KeyUsageDigitalSignature
	c.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}
	return sign(t, c, nil)
}

// Issued returns a certificate for 127.0.0.1 from a new authority. The change
// function, if any, edits it before it is signed.
func Issued(t testing.TB, change func(*x509.Certificate)) Cert {
	ca := template("Test CA")
	ca.IsCA = true
	ca.KeyUsage = x509.KeyUsageCertSign
	c := template("Test server")
	c.IPAddresses = []net.IP{net.ParseIP("127.0.0.1")}
	c.KeyUsage = x509.KeyUsageDigitalSignature
	c.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}
	if change != nil {
		change(c)
	}
	parent := sign(t, ca, nil)
	return sign(t, c, &parent)
}

func sign(t testing.TB, c *x509.Certificate, parent *Cert) Cert {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	issuer, issuerKey := c, any(key)
	if parent != nil {
		issuer, issuerKey = parent.TLS.Leaf, parent.TLS.PrivateKey
	}
	der, err := x509.CreateCertificate(rand.Reader, c, issuer, &key.PublicKey, issuerKey)
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	out := Cert{TLS: tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key, Leaf: leaf}}
	if parent != nil {
		out.CAPEM = parent.CAPEM
	} else {
		out.CAPEM = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	}
	return out
}
