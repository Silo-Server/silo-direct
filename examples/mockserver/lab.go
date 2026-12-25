package main

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"log"
	"math/big"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"sync"
	"time"
)

// The trust lab is what the Android trust checks run against (-lab). Two extra listeners, "coord" for the coordination leg and
// "signal" for the signaling leg, answer with a certificate that the test picks at run time, so each leg is verified apart from
// the other. The mock also reports who registered, who opened the signaling socket, and how many TLS handshakes each listener
// saw the client refuse: a client that refuses the certificate is the only thing that raises that count. The mock also counts the requests of the
// client's speed check.
//
// A mode names the certificate a listener presents:
//
//	good       signed by the mock CA, names the advertised addresses
//	wronghost  signed by the mock CA, names only wrong.test
//	expired    signed by the mock CA, names the advertised addresses, expired yesterday
//	otherca    signed by a CA nobody trusts
//	userca     signed by a CA that scripts/run-android-tests.sh installs as a user certificate on the emulator
const (
	modeGood      = "good"
	modeWrongHost = "wronghost"
	modeExpired   = "expired"
	modeOtherCA   = "otherca"
	modeUserCA    = "userca"
)

type lab struct {
	certs map[string]*tls.Certificate

	mu         sync.Mutex
	mode       map[string]string // listener name to mode
	registered map[string]bool   // device IDs that registered with coordination
	signaled   map[string]bool   // device IDs that opened the signaling socket
	refused    map[string]int    // listener name to TLS handshakes that the client refused
	checks     int               // speed check requests that carried an enrollment ticket
}

// The listeners' names; the lab's ports are the origin's port plus these.
var labListeners = map[string]int{"coord": 10, "signal": 11}

func newLab(p *pki, outDir string) (*lab, error) {
	l := &lab{
		certs:      map[string]*tls.Certificate{},
		mode:       map[string]string{"coord": modeGood, "signal": modeGood},
		registered: map[string]bool{},
		signaled:   map[string]bool{},
		refused:    map[string]int{},
	}
	l.certs[modeGood] = &p.leaf
	now := time.Now()
	issue := func(ca *x509.Certificate, caKey *ecdsa.PrivateKey, dns []string, withIPs bool, notAfter time.Time) (*tls.Certificate, error) {
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			return nil, err
		}
		tmpl := &x509.Certificate{
			SerialNumber: big.NewInt(now.UnixNano()),
			Subject:      pkix.Name{CommonName: "example mock server"},
			DNSNames:     dns,
			NotBefore:    now.Add(-48 * time.Hour),
			NotAfter:     notAfter,
			KeyUsage:     x509.KeyUsageDigitalSignature,
			ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		}
		if withIPs {
			tmpl.IPAddresses = p.ips
		}
		der, err := x509.CreateCertificate(rand.Reader, tmpl, ca, &key.PublicKey, caKey)
		if err != nil {
			return nil, err
		}
		return &tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, nil
	}
	var err error
	if l.certs[modeWrongHost], err = issue(p.ca, p.caKey, []string{"wrong.test"}, false, now.Add(24*time.Hour)); err != nil {
		return nil, err
	}
	if l.certs[modeExpired], err = issue(p.ca, p.caKey, []string{"localhost"}, true, now.Add(-24*time.Hour)); err != nil {
		return nil, err
	}
	for _, m := range []string{modeOtherCA, modeUserCA} {
		ca, caKey, caDER, err := newTestCA("mock lab "+m+" CA", now)
		if err != nil {
			return nil, err
		}
		if l.certs[m], err = issue(ca, caKey, []string{"localhost"}, true, now.Add(24*time.Hour)); err != nil {
			return nil, err
		}
		if err := os.WriteFile(filepath.Join(outDir, m+".pem"), pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER}), 0o644); err != nil {
			return nil, err
		}
	}
	return l, nil
}

// tlsConfig is the TLS configuration of the listener name: it presents the certificate of the listener's current mode. It allows
// TLS 1.2, as pki.tcpTLS does, for the platform client of Android 7.
func (l *lab) tlsConfig(name string) *tls.Config {
	return &tls.Config{MinVersion: tls.VersionTLS12, GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
		l.mu.Lock()
		defer l.mu.Unlock()
		return l.certs[l.mode[name]], nil
	}}
}

// refusals is the error log of a lab listener: it counts the handshakes that the client ended with a TLS alert.
func (l *lab) refusals(name string) *log.Logger {
	return log.New(refusalWriter{l, name}, "", 0)
}

type refusalWriter struct {
	l    *lab
	name string
}

func (w refusalWriter) Write(p []byte) (int, error) {
	if bytes.Contains(p, []byte("TLS handshake error")) && bytes.Contains(p, []byte("remote error: tls:")) {
		w.l.mu.Lock()
		w.l.refused[w.name]++
		w.l.mu.Unlock()
	}
	log.Printf("mockserver: %s: %s", w.name, bytes.TrimSpace(p))
	return len(p), nil
}

// The nil lab (a run without -lab) records nothing.

func (l *lab) noteRegistered(device string) {
	if l != nil {
		l.mu.Lock()
		l.registered[device] = true
		l.mu.Unlock()
	}
}

func (l *lab) noteSignaled(device string) {
	if l != nil {
		l.mu.Lock()
		l.signaled[device] = true
		l.mu.Unlock()
	}
}

// seen answers GET /mock/seen.
func (l *lab) seen(w http.ResponseWriter, _ *http.Request) {
	l.mu.Lock()
	defer l.mu.Unlock()
	keys := func(m map[string]bool) []string {
		out := make([]string, 0, len(m))
		for k := range m {
			out = append(out, k)
		}
		slices.Sort(out)
		return out
	}
	writeJSON(w, http.StatusOK, map[string]any{"registered": keys(l.registered), "signaled": keys(l.signaled), "refused": l.refused, "speed_checks": l.checks})
}

// speedCheck counts the requests of the client's speed check on the regular path, and answers none: the check ends as unknown.
func (l *lab) speedCheck(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Silo-Signaling-Ticket") != "" {
		l.mu.Lock()
		l.checks++
		l.mu.Unlock()
	}
	http.NotFound(w, r)
}

// setMode answers POST /mock/mode with {"coord": MODE, "signal": MODE}; a listener left out keeps its mode.
func (l *lab) setMode(w http.ResponseWriter, r *http.Request) {
	var body map[string]string
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<12)).Decode(&body); err != nil {
		problem(w, http.StatusBadRequest, "invalid_request")
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	for name, mode := range body {
		if _, ok := labListeners[name]; !ok || l.certs[mode] == nil {
			problem(w, http.StatusBadRequest, "unknown_listener_or_mode")
			return
		}
	}
	for name, mode := range body {
		l.mode[name] = mode
	}
	writeJSON(w, http.StatusOK, l.mode)
}

// listen starts the lab's two listeners next to the origin on port.
func (l *lab) listen(port int, handler http.Handler, errs chan<- error) []*http.Server {
	var servers []*http.Server
	for name, offset := range labListeners {
		srv := &http.Server{
			Addr:              ":" + strconv.Itoa(port+offset),
			Handler:           handler,
			TLSConfig:         l.tlsConfig(name),
			ErrorLog:          l.refusals(name),
			ReadHeaderTimeout: 10 * time.Second,
		}
		servers = append(servers, srv)
		go func() { errs <- srv.ListenAndServeTLS("", "") }()
	}
	return servers
}
