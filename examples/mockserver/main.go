// Command mockserver is the server the example apps play from. It answers the routes a Silo playback plan uses, the way a Silo
// server answers them, and runs a real device-core host engine and coordination service behind them, so the bundle on a phone
// or simulator finds the direct path, enrolls, signals and fetches media through its loopback gateway for real.
//
// It is a test fixture: one account, one item, one media file, one bearer token, and a CA made at start that the example
// trusts. It checks no password and keeps nothing between runs.
//
//	mockserver -out DIR [-port 8443] [-engine-port 8444] [-advertise 10.0.2.2,127.0.0.1] [-token T] [-item ID] [-engine-log]
//
// -out receives ca.pem (the certificate authority the app must trust) and ready.json (what a script needs to configure the
// app: the port, the TLS pin, the token and the item). The server writes ready.json when it is serving.
package main

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"log"
	"net/http"
	"net/netip"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/quic-go/quic-go/http3"
)

func main() {
	out := flag.String("out", "", "folder that receives ca.pem and ready.json (required)")
	port := flag.Int("port", 8443, "port of the HTTPS origin (TCP) and its HTTP/3 listener (UDP)")
	enginePort := flag.Int("engine-port", 8444, "UDP port of the host engine, which the direct path reaches")
	advertise := flag.String("advertise", "10.0.2.2,127.0.0.1", "comma-separated addresses the host engine tells devices to dial: 10.0.2.2 is the Android emulator's name for this machine, 127.0.0.1 the iOS simulator's")
	token := flag.String("token", "example-token", "the bearer token the API and the media routes accept")
	item := flag.String("item", "example-item", "the one item the server can play")
	engineLog := flag.Bool("engine-log", false, "write the host engine's debug log (magicsock's discovery and path lines) to the log")
	fixtures := flag.String("trust-fixtures", "", "write the certificates of the Android trust test to this folder and exit")
	flag.Parse()
	if *fixtures != "" {
		if err := writeTrustFixtures(*fixtures); err != nil {
			log.Fatalf("mockserver: %v", err)
		}
		return
	}
	if *out == "" {
		log.Fatal("mockserver: -out is required")
	}

	var addrs []netip.Addr
	for _, s := range strings.Split(*advertise, ",") {
		a, err := netip.ParseAddr(strings.TrimSpace(s))
		if err != nil {
			log.Fatalf("mockserver: -advertise: %v", err)
		}
		addrs = append(addrs, a)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	pki, err := newPKI(addrs)
	if err != nil {
		log.Fatalf("mockserver: %v", err)
	}
	if err := os.MkdirAll(*out, 0o755); err != nil {
		log.Fatalf("mockserver: %v", err)
	}
	if err := os.WriteFile(filepath.Join(*out, "ca.pem"), pki.caPEM, 0o644); err != nil {
		log.Fatalf("mockserver: %v", err)
	}

	host, err := startHost(ctx, hostConfig{enginePort: uint16(*enginePort), advertise: addrs, tls: pki.serverTLS(), pin: pki.pin, engineLog: *engineLog})
	if err != nil {
		log.Fatalf("mockserver: %v", err)
	}
	defer host.close()

	api := &api{token: *token, item: *item, host: host, pin: pki.pin, port: *port}
	handler := api.routes()
	host.serveMedia(logMedia("direct", handler))

	tcp := &http.Server{
		Addr:              ":" + strconv.Itoa(*port),
		Handler:           altSvc(*port, logMedia("origin", handler)),
		TLSConfig:         pki.serverTLS(),
		ReadHeaderTimeout: 10 * time.Second,
	}
	h3 := &http3.Server{Addr: ":" + strconv.Itoa(*port), TLSConfig: http3.ConfigureTLSConfig(pki.serverTLS()), Handler: logMedia("origin", handler)}
	errs := make(chan error, 2)
	go func() { errs <- tcp.ListenAndServeTLS("", "") }()
	go func() { errs <- h3.ListenAndServe() }()

	ready, err := json.Marshal(map[string]any{"port": *port, "engine_port": *enginePort, "tls_pin": pki.pin, "token": *token, "item": *item})
	if err != nil {
		log.Fatalf("mockserver: %v", err)
	}
	// ready.json appears last, so a script that waits for it finds the server answering.
	if err := os.WriteFile(filepath.Join(*out, "ready.json"), ready, 0o644); err != nil {
		log.Fatalf("mockserver: %v", err)
	}
	log.Printf("mockserver: serving https on :%d (TCP and UDP), host engine on UDP :%d, TLS pin %s", *port, *enginePort, pki.pin)

	select {
	case <-ctx.Done():
	case err := <-errs:
		if !errors.Is(err, http.ErrServerClosed) {
			log.Printf("mockserver: %v", err)
		}
	}
	shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = tcp.Shutdown(shutdown)
	_ = h3.Close()
}

// altSvc advertises HTTP/3 on the origin's own port, as a server that serves it does.
func altSvc(port int, next http.Handler) http.Handler {
	value := `h3=":` + strconv.Itoa(port) + `"; ma=86400`
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Alt-Svc", value)
		next.ServeHTTP(w, r)
	})
}

// pinOf is the TLS pin the capability document carries: the base64 SHA-256 digest of the certificate's public key.
func pinOf(spki []byte) string {
	sum := sha256.Sum256(spki)
	return base64.StdEncoding.EncodeToString(sum[:])
}

// logMedia logs each media request with the way it arrived: via=direct is the host engine's HTTP/3 server, the direct path;
// via=origin is the HTTPS origin, the regular path. The example rows read these lines to show where the media flowed.
func logMedia(via string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/stream/") {
			log.Printf("media via=%s proto=%s range=%q", via, r.Proto, r.Header.Get("Range"))
		}
		next.ServeHTTP(w, r)
	})
}
