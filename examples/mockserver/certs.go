package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"math/big"
	"net"
	"net/netip"
	"time"
)

// pki is the certificate authority the example trusts and the server certificate it signed. Both exist for this run only.
type pki struct {
	caPEM []byte
	leaf  tls.Certificate
	pin   string
	ca    *x509.Certificate
	caKey *ecdsa.PrivateKey
	ips   []net.IP
}

// newPKI makes a CA and a server certificate for localhost, 127.0.0.1, ::1 and each advertised address, so the one certificate
// serves the emulator's name for this machine and the simulator's.
func newPKI(addrs []netip.Addr) (*pki, error) {
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("CA key: %w", err)
	}
	now := time.Now()
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "example mock server CA"},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(7 * 24 * time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		return nil, fmt.Errorf("CA certificate: %w", err)
	}
	ca, err := x509.ParseCertificate(caDER)
	if err != nil {
		return nil, err
	}

	leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("server key: %w", err)
	}
	ips := []net.IP{net.ParseIP("127.0.0.1"), net.ParseIP("::1")}
	for _, a := range addrs {
		ips = append(ips, net.IP(a.AsSlice()))
	}
	leafTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: "example mock server"},
		DNSNames:     []string{"localhost"},
		IPAddresses:  ips,
		NotBefore:    now.Add(-time.Hour),
		NotAfter:     now.Add(7 * 24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, leafTmpl, ca, &leafKey.PublicKey, caKey)
	if err != nil {
		return nil, fmt.Errorf("server certificate: %w", err)
	}
	leaf, err := x509.ParseCertificate(leafDER)
	if err != nil {
		return nil, err
	}
	return &pki{
		caPEM: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER}),
		leaf:  tls.Certificate{Certificate: [][]byte{leafDER}, PrivateKey: leafKey},
		pin:   pinOf(leaf.RawSubjectPublicKeyInfo),
		ca:    ca,
		caKey: caKey,
		ips:   ips,
	}, nil
}

// serverTLS is a fresh TLS configuration for one QUIC listener, which needs TLS 1.3: each listener changes its own copy.
func (p *pki) serverTLS() *tls.Config {
	return &tls.Config{MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{p.leaf}}
}

// tcpTLS is a fresh TLS configuration for one TCP listener. It allows TLS 1.2 because a real server does and Android 7 (API 24)
// has no TLS 1.3: an app's platform client could not reach the mock otherwise.
func (p *pki) tcpTLS() *tls.Config {
	cfg := p.serverTLS()
	cfg.MinVersion = tls.VersionTLS12
	return cfg
}
