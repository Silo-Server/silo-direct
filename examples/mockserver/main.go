// Command mockserver is the server the example apps play from. It answers the routes a Silo playback plan uses, the way a Silo
// server answers them, and runs a real device-core host engine and coordination service behind them, so the bundle on a phone
// or simulator finds the direct path, enrolls, signals and fetches media through its loopback gateway for real.
//
// It is a test fixture: one account, one profile, one item, one media file, one bearer token, and a CA made at start that the
// example trusts. It checks no password and keeps nothing between runs.
//
// It refuses a request that lacks what a Silo server requires on the routes the examples use: the token, the profile header,
// and a whole playback start (api.go). -lab asks for no profile and takes a short start (see viewer and labStart).
//
//	mockserver -out DIR [-port 8443] [-engine-port 8444] [-advertise 10.0.2.2,127.0.0.1] [-token T] [-profile ID] [-item ID] [-lab]
//
// -out receives ca.pem (the certificate authority the app must trust) and ready.json (what a script needs to configure the
// app: the port, the TLS pin, the token, the profile and the item). The server writes ready.json when it is serving.
//
// The item ID plays as a progressive MP4. The ID with "-hls" added plays as native HLS: a master playlist, a media playlist and
// two MPEG-TS segments, cut from the same media. Both need the bearer token. The ID with "-slow" added plays the MP4 at about
// 160 kbit/s under a plan that says the video needs 4 Mbit/s.
//
// -lab adds the trust lab (lab.go) for the Android checks; it also writes otherca.pem and userca.pem to -out. It names a speed
// test route in the capability document and counts the speed checks that reach it.
package main

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"log"
	"net"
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

	"github.com/darthShadow/shunpike/coordination/protocol"
)

func main() {
	out := flag.String("out", "", "folder that receives ca.pem and ready.json (required)")
	port := flag.Int("port", 8443, "port of the HTTPS origin (TCP) and its HTTP/3 listener (UDP)")
	enginePort := flag.Int("engine-port", 8444, "UDP port of the host engine, which the direct path reaches")
	advertise := flag.String("advertise", "10.0.2.2,127.0.0.1", "comma-separated addresses the host engine tells devices to dial: 10.0.2.2 is the Android emulator's name for this machine, 127.0.0.1 the iOS simulator's")
	token := flag.String("token", "example-token", "the bearer token the API and the media routes accept")
	profile := flag.String("profile", "example-profile", "the one household profile, which the X-Profile-Id header names")
	item := flag.String("item", "example-item", "the one item the server can play")
	labOn := flag.Bool("lab", false, "serve the trust lab: two extra TLS listeners whose certificate the test picks, and who-registered reports")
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

	cfg := hostConfig{enginePort: uint16(*enginePort), advertise: addrs, tls: pki.serverTLS(), pin: pki.pin}
	var trustLab *lab
	if *labOn {
		if trustLab, err = newLab(pki, *out); err != nil {
			log.Fatalf("mockserver: %v", err)
		}
		// The signaling leg is dialed at the lab's own listener, so its certificate is chosen apart from the coordination leg's.
		signalURL := "https://" + net.JoinHostPort(addrs[0].String(), strconv.Itoa(*port+labListeners["signal"])) + "/coordination/signal"
		cfg.regions = []protocol.Region{{ID: 0, Code: "default", URL: signalURL}}
		cfg.lab = trustLab
	}
	host, err := startHost(ctx, cfg)
	if err != nil {
		log.Fatalf("mockserver: %v", err)
	}
	defer host.close()

	api := &api{token: *token, profile: *profile, item: *item, host: host, pin: pki.pin, port: *port, lab: trustLab}
	handler := api.routes()
	if err := host.serveMedia(logMedia("direct", handler)); err != nil {
		log.Fatalf("mockserver: host media server: %v", err)
	}

	tcp := &http.Server{
		Addr:              ":" + strconv.Itoa(*port),
		Handler:           altSvc(*port, logMedia("origin", handler)),
		TLSConfig:         pki.tcpTLS(),
		ReadHeaderTimeout: 10 * time.Second,
	}
	h3 := &http3.Server{Addr: ":" + strconv.Itoa(*port), TLSConfig: http3.ConfigureTLSConfig(pki.serverTLS()), Handler: logMedia("origin", handler)}
	errs := make(chan error, 4)
	go func() { errs <- tcp.ListenAndServeTLS("", "") }()
	go func() { errs <- h3.ListenAndServe() }()
	var labServers []*http.Server
	if trustLab != nil {
		labServers = trustLab.listen(*port, handler, errs)
	}

	ready, err := json.Marshal(map[string]any{"port": *port, "engine_port": *enginePort, "tls_pin": pki.pin, "token": *token, "profile": *profile, "item": *item, "lab": trustLab != nil})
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
	for _, srv := range labServers {
		_ = srv.Shutdown(shutdown)
	}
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
// via=origin is the HTTPS origin, the regular path. kind says which item it was. The example rows read these lines to show where
// the media flowed.
func logMedia(via string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		kind := ""
		switch {
		case strings.Contains(r.URL.Path, "/stream/"):
			kind = "progressive"
		case strings.Contains(r.URL.Path, "/transcode/"):
			kind = "hls"
		}
		if kind != "" {
			// auth says whether the app's bearer token arrived: it is what the app attached and the gateway forwarded.
			log.Printf("media via=%s kind=%s proto=%s range=%q auth=%t", via, kind, r.Proto, r.Header.Get("Range"), r.Header.Get("Authorization") != "")
		}
		next.ServeHTTP(w, r)
	})
}
