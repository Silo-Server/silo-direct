package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"time"
)

// writeTrustFixtures writes the certificates the Android trust test checks, to dir:
//
//	ca.pem       the CA the test's network security config trusts for trusted.test (the test copies it into its resources)
//	good.der     a chain (leaf, CA) for trusted.test that the CA signed and that is valid now
//	expired.der  the same, with a leaf whose validity ended yesterday
//	otherca.der  a valid chain for trusted.test signed by a CA the configuration does not trust
//
// A chain is its DER certificates joined, leaf first, which is what the device core hands the trust check.
func writeTrustFixtures(dir string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	now := time.Now()
	ca, caKey, caDER, err := newTestCA("trust fixture CA", now)
	if err != nil {
		return err
	}
	other, otherKey, otherDER, err := newTestCA("trust fixture other CA", now)
	if err != nil {
		return err
	}
	chain := func(parent *x509.Certificate, parentKey *ecdsa.PrivateKey, parentDER []byte, notBefore, notAfter time.Time) ([]byte, error) {
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			return nil, err
		}
		tmpl := &x509.Certificate{
			SerialNumber: big.NewInt(now.UnixNano()),
			Subject:      pkix.Name{CommonName: "trusted.test"},
			DNSNames:     []string{"trusted.test"},
			NotBefore:    notBefore,
			NotAfter:     notAfter,
			KeyUsage:     x509.KeyUsageDigitalSignature,
			ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		}
		leaf, err := x509.CreateCertificate(rand.Reader, tmpl, parent, &key.PublicKey, parentKey)
		if err != nil {
			return nil, err
		}
		return append(leaf, parentDER...), nil
	}
	files := map[string][]byte{"ca.pem": pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})}
	if files["good.der"], err = chain(ca, caKey, caDER, now.Add(-time.Hour), now.Add(24*time.Hour)); err != nil {
		return err
	}
	if files["expired.der"], err = chain(ca, caKey, caDER, now.Add(-48*time.Hour), now.Add(-24*time.Hour)); err != nil {
		return err
	}
	if files["otherca.der"], err = chain(other, otherKey, otherDER, now.Add(-time.Hour), now.Add(24*time.Hour)); err != nil {
		return err
	}
	for name, data := range files {
		if err := os.WriteFile(filepath.Join(dir, name), data, 0o644); err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
	}
	return nil
}

func newTestCA(name string, now time.Time) (*x509.Certificate, *ecdsa.PrivateKey, []byte, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, nil, err
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(now.UnixNano()),
		Subject:               pkix.Name{CommonName: name},
		NotBefore:             now.Add(-72 * time.Hour),
		NotAfter:              now.Add(7 * 24 * time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return nil, nil, nil, err
	}
	cert, err := x509.ParseCertificate(der)
	return cert, key, der, err
}
