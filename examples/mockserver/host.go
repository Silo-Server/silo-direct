package main

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"time"

	"github.com/coder/websocket"
	"github.com/quic-go/quic-go/http3"
	"tailscale.com/net/wsconn"
	"tailscale.com/types/key"

	"github.com/darthShadow/shunpike/coordination/protocol"
	"github.com/darthShadow/shunpike/coordination/server"
	"github.com/darthShadow/shunpike/coordination/signaling"
	"github.com/darthShadow/shunpike/engine"
	"github.com/darthShadow/shunpike/engine/peerhttp3"
)

// ticketHeader carries the signed ticket the app got from the enrollment route; the coordination service reads the device's
// identity from it, as Silo's does.
const ticketHeader = "Silo-Signaling-Ticket"

type hostConfig struct {
	enginePort uint16
	advertise  []netip.Addr
	tls        *tls.Config
	pin        string
	regions    []protocol.Region // the signaling regions the netmap names; none means the coordination URL plus /signal
	lab        *lab              // nil outside -lab
}

// host is the device-core host side: a coordination server with its signaling region, and the host engine that serves media
// over the direct path. It follows the shape of shunpike's own integration test, with the addresses it tells devices to dial
// set by flag, because a device inside an emulator reaches this machine under another name.
type host struct {
	cfg    hostConfig
	secret []byte
	srv    *server.Server
	dir    *server.Directory
	region *signaling.Region
	eng    *engine.Engine
	h3     *http3.Server
	served chan error
	cancel context.CancelFunc
}

func startHost(parent context.Context, cfg hostConfig) (*host, error) {
	ctx, cancel := context.WithCancel(parent)
	h := &host{cfg: cfg, secret: make([]byte, 32), cancel: cancel, served: make(chan error, 1)}
	if _, err := rand.Read(h.secret); err != nil {
		cancel()
		return nil, err
	}

	store := server.NewMemoryStore()
	srv, err := server.New(server.Options{Store: store, HoldTimeout: time.Second, ReconcileInterval: time.Second, Regions: cfg.regions})
	if err != nil {
		cancel()
		return nil, fmt.Errorf("coordination server: %w", err)
	}
	dir := server.NewDirectory(store, server.DirectoryOptions{RefreshInterval: time.Second})
	region, err := signaling.NewRegion(signaling.RegionOptions{Server: srv, Directory: dir})
	if err != nil {
		cancel()
		return nil, fmt.Errorf("signaling region: %w", err)
	}
	h.srv, h.dir, h.region = srv, dir, region
	go func() { _ = srv.Run(ctx) }()
	go func() { _ = dir.Run(ctx) }()

	ready := make(chan struct{})
	eng, err := engine.New(ctx, engine.Config{
		PrivateKey:    engine.NodePrivateFromBytes(key.NewNode().Raw32()),
		Port:          cfg.enginePort,
		StaticNetwork: true,
		Signaling: &engine.Signaling{Dial: func(c context.Context, _ string) (net.Conn, error) {
			select {
			case <-ready:
			case <-c.Done():
				return nil, c.Err()
			}
			return region.DialLocal(ctx)
		}},
	})
	if err != nil {
		cancel()
		_ = region.Close()
		return nil, fmt.Errorf("host engine: %w", err)
	}
	h.eng = eng

	h.publish(ctx)
	close(ready)
	go h.keep(ctx)
	return h, nil
}

// publish tells the coordination service where the host is. The endpoints are the advertised addresses at the engine's port,
// not the interface addresses the engine sees: a device in an emulator dials this machine as 10.0.2.2.
func (h *host) publish(ctx context.Context) {
	port := h.cfg.enginePort
	if ap, err := netip.ParseAddrPort(h.eng.PacketConn().LocalAddr().String()); err == nil {
		port = ap.Port()
	}
	var endpoints []netip.AddrPort
	for _, a := range h.cfg.advertise {
		endpoints = append(endpoints, netip.AddrPortFrom(a, port))
	}
	if err := h.srv.PutHost(ctx, server.HostEntry{Label: "host", NodeKey: h.eng.PublicKey(), DiscoKey: h.eng.DiscoKey(), Endpoints: endpoints}); err != nil {
		log.Printf("mockserver: publish the host: %v", err)
		return
	}
	if reg, err := h.eng.Registration(); err == nil {
		for _, c := range reg.Confirmations {
			_ = h.srv.SetConfirmation(ctx, "host", c)
		}
	}
}

// keep feeds the directory's devices to the host engine as peers and renews the host's presence.
func (h *host) keep(ctx context.Context) {
	feed := func() {
		var peers []engine.Peer
		for _, p := range h.dir.Devices() {
			peers = append(peers, engine.Peer{NodeKey: p.NodeKey, DiscoKey: p.DiscoKey, Endpoints: p.Endpoints, Expires: p.Expires})
		}
		_ = h.eng.SetPeers(peers)
	}
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	seen := map[protocol.NodeKey]string{}
	for {
		select {
		case <-ctx.Done():
			return
		case <-h.eng.RegistrationChanged():
			h.publish(ctx)
		case <-h.dir.Changed():
			feed()
		case <-tick.C:
			h.publish(ctx)
			feed()
			h.logPaths(seen)
		}
	}
}

// logPaths writes one log line each time the host engine's view of a device changes: the endpoints the device registered, and
// the path class and endpoint the engine observes. A run that fails on the device then shows which address a direct path used.
func (h *host) logPaths(seen map[protocol.NodeKey]string) {
	for _, p := range h.dir.Devices() {
		path := h.eng.Path(p.NodeKey)
		line := fmt.Sprintf("path=%s endpoint=%s registered=%v", path.Class, path.Endpoint, p.Endpoints)
		if seen[p.NodeKey] != line {
			seen[p.NodeKey] = line
			log.Printf("mockserver: device %s %s", p.NodeKey.String()[:16], line)
		}
	}
}

// serveMedia starts the host's HTTP/3 server on the engine's packet connection, with the same routes as the HTTPS origin.
func (h *host) serveMedia(handler http.Handler) {
	h.h3 = peerhttp3.NewServer(h.eng, h.cfg.tls, peerhttp3.DefaultServerPolicy(), handler)
	go func() { h.served <- h.h3.Serve(h.eng.PacketConn()) }()
}

func (h *host) close() {
	h.cancel()
	if h.h3 != nil {
		_ = h.h3.Close()
		if err := <-h.served; err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Printf("mockserver: host media server: %v", err)
		}
	}
	_ = h.eng.Close()
	_ = h.region.Close()
}

// nodeKey is the host's public key as the capability document writes it.
func (h *host) nodeKey() (string, error) {
	text, err := h.eng.PublicKey().MarshalText()
	return string(text), err
}

// enroll authorizes a device's node key for the account and returns the ticket that authenticates it to coordination.
func (h *host) enroll(ctx context.Context, device string, nodeKey protocol.NodeKey, expires time.Time) (string, error) {
	ref := server.DeviceRef{Account: "account", Device: server.DeviceID(device)}
	if _, err := h.srv.Enroll(ctx, ref, nodeKey, nil, expires); err != nil {
		return "", err
	}
	return sign(h.secret, server.Principal{Ref: ref, NodeKey: nodeKey, Expires: expires}), nil
}

// The ticket is the principal as JSON and an HMAC of it, both base64: enough to bind a request to a device for a test.

type claims struct {
	Account string           `json:"account"`
	Device  string           `json:"device"`
	NodeKey protocol.NodeKey `json:"node_key"`
	Expires time.Time        `json:"expires"`
}

func mac(secret []byte, payload string) []byte {
	m := hmac.New(sha256.New, secret)
	m.Write([]byte(payload))
	return m.Sum(nil)
}

func sign(secret []byte, p server.Principal) string {
	payload, err := json.Marshal(claims{string(p.Ref.Account), string(p.Ref.Device), p.NodeKey, p.Expires})
	if err != nil {
		panic(err) // the claims always encode
	}
	body := base64.RawURLEncoding.EncodeToString(payload)
	return body + "." + base64.RawURLEncoding.EncodeToString(mac(secret, body))
}

func verify(secret []byte, ticket string) (server.Principal, bool) {
	body, sig, ok := strings.Cut(ticket, ".")
	if !ok {
		return server.Principal{}, false
	}
	want, err := base64.RawURLEncoding.DecodeString(sig)
	if err != nil || !hmac.Equal(want, mac(secret, body)) {
		return server.Principal{}, false
	}
	payload, err := base64.RawURLEncoding.DecodeString(body)
	if err != nil {
		return server.Principal{}, false
	}
	var c claims
	if err := json.Unmarshal(payload, &c); err != nil {
		return server.Principal{}, false
	}
	return server.Principal{Ref: server.DeviceRef{Account: server.AccountID(c.Account), Device: server.DeviceID(c.Device)}, NodeKey: c.NodeKey, Expires: c.Expires}, true
}

// coordination serves POST /registration, GET /netmap and the WebSocket GET /signal, each behind the ticket.
func (h *host) coordination() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /registration", h.registration)
	mux.HandleFunc("GET /netmap", h.netmap)
	mux.HandleFunc("GET /signal", h.signal)
	return mux
}

func (h *host) principal(w http.ResponseWriter, r *http.Request) (server.Principal, bool) {
	p, ok := verify(h.secret, r.Header.Get(ticketHeader))
	if !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
	}
	return p, ok
}

func fail(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, server.ErrUnauthorized):
		http.Error(w, "unauthorized", http.StatusUnauthorized)
	case errors.Is(err, protocol.ErrTooLarge):
		http.Error(w, "too large", http.StatusRequestEntityTooLarge)
	case errors.Is(err, protocol.ErrInvalid):
		http.Error(w, "invalid", http.StatusBadRequest)
	case errors.Is(err, context.Canceled):
	default:
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
	}
}

func (h *host) registration(w http.ResponseWriter, r *http.Request) {
	p, ok := h.principal(w, r)
	if !ok {
		return
	}
	reg, err := protocol.DecodeRegistration(r.Body)
	if err != nil {
		fail(w, err)
		return
	}
	if err := h.srv.Register(r.Context(), p, reg); err != nil {
		fail(w, err)
		return
	}
	h.cfg.lab.noteRegistered(string(p.Ref.Device))
	w.WriteHeader(http.StatusNoContent)
}

func (h *host) netmap(w http.ResponseWriter, r *http.Request) {
	p, ok := h.principal(w, r)
	if !ok {
		return
	}
	m, err := h.srv.Netmap(r.Context(), p, r.URL.Query().Get("version"))
	if err != nil {
		fail(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(m)
}

// socketConn closes the WebSocket at once, which the region needs when it ends a connection at the ticket's expiry.
type socketConn struct {
	net.Conn
	socket *websocket.Conn
}

func (c *socketConn) Close() error { return c.socket.CloseNow() }

func (h *host) signal(w http.ResponseWriter, r *http.Request) {
	p, ok := h.principal(w, r)
	if !ok {
		return
	}
	if _, err := h.srv.Authorize(r.Context(), p); err != nil {
		fail(w, err)
		return
	}
	h.cfg.lab.noteSignaled(string(p.Ref.Device))
	socket, err := websocket.Accept(w, r, &websocket.AcceptOptions{Subprotocols: []string{"derp"}})
	if err != nil {
		return
	}
	defer func() { _ = socket.CloseNow() }()
	conn := &socketConn{Conn: wsconn.NetConn(r.Context(), socket, websocket.MessageBinary, r.RemoteAddr), socket: socket}
	_ = h.region.Serve(r.Context(), conn, p)
}
