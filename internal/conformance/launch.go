package conformance

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"

	"github.com/darthShadow/shunpike/coordination/protocol"
	"github.com/darthShadow/shunpike/engine"
	"github.com/darthShadow/shunpike/engine/coordclient"
	peer "github.com/darthShadow/shunpike/engine/peerhttp3"
)

// NodeKeyString returns the public node key of a 32-byte private key, as enrollment
// takes it: "nodekey:" and 64 lowercase hex digits.
func NodeKeyString(key []byte) string {
	var seed [32]byte
	copy(seed[:], key)
	return engine.NodePrivateFromBytes(seed).Public().String()
}

// PinnedTLS returns a TLS 1.3 configuration that trusts the server whose public key
// hashes to pin, the base64 SHA-256 of its SubjectPublicKeyInfo, whatever its
// certificate chain and hostname say. A pin that is not one, a server with no
// certificate and a key that hashes differently fail the handshake.
func PinnedTLS(pin string) *tls.Config {
	want, err := base64.StdEncoding.DecodeString(pin)
	return &tls.Config{MinVersion: tls.VersionTLS13, InsecureSkipVerify: true, VerifyConnection: func(cs tls.ConnectionState) error {
		if err != nil || len(want) != sha256.Size || len(cs.PeerCertificates) == 0 {
			return errors.New("invalid TLS pin or missing certificate")
		}
		got := sha256.Sum256(cs.PeerCertificates[0].RawSubjectPublicKeyInfo)
		if subtle.ConstantTimeCompare(got[:], want) != 1 {
			return errors.New("TLS SPKI pin mismatch")
		}
		return nil
	}}
}

// capabilityDoc is the part of the capability document the live launcher reads.
type capabilityDoc struct {
	TLSPin           string   `json:"tls_pin"`
	STUNServers      []string `json:"stun_servers"`
	ACKDecimation    *bool    `json:"ack_decimation"`
	ReceiveWindowMiB *int     `json:"receive_window_mib"`
	Hosts            []struct {
		HostID  string `json:"host_id"`
		NodeKey string `json:"node_key"`
		State   string `json:"state"`
	} `json:"hosts"`
}

// LiveLauncher starts the real engine and coordination client, as shunpike's own
// API does, with no device core: cold mode measures what the engine alone does.
type LiveLauncher struct{ Logger *slog.Logger }

// Launch starts the engine and its coordination client. It does not wait for a
// path: the caller reads Path when it needs it.
func (l LiveLauncher) Launch(ctx context.Context, c LaunchConfig) (Session, error) {
	var doc capabilityDoc
	if err := json.Unmarshal(c.Capability, &doc); err != nil {
		return nil, errors.New("the capability document is not the expected JSON")
	}
	var hostID string
	var hostKey protocol.NodeKey
	for _, h := range doc.Hosts {
		var k protocol.NodeKey
		if h.State == "available" && h.HostID != "" && k.UnmarshalText([]byte(h.NodeKey)) == nil && !k.IsZero() {
			hostID, hostKey = h.HostID, k
			break
		}
	}
	if hostID == "" {
		return nil, errors.New("the capability lists no available direct host")
	}
	policy := engine.DefaultDialPolicy()
	if doc.ReceiveWindowMiB != nil {
		w := uint64(*doc.ReceiveWindowMiB) << 20
		policy.MaxStreamReceiveWindow = w
		policy.InitialStreamReceiveWindow = min(policy.InitialStreamReceiveWindow, w)
	}
	if doc.ACKDecimation != nil {
		policy.ACKDecimation = *doc.ACKDecimation
	}
	if err := policy.Validate(); err != nil {
		return nil, fmt.Errorf("capability receive window or ACK rate: %w", err)
	}
	var seed [32]byte
	copy(seed[:], c.Key)
	tlsConf := PinnedTLS(c.TLSPin)
	headers := func(context.Context) (http.Header, error) {
		h := http.Header{}
		h.Set(c.TicketHeader, c.Ticket)
		return h, nil
	}
	e, err := engine.New(ctx, engine.Config{
		PrivateKey: engine.NodePrivateFromBytes(seed), StaticNetwork: true, STUNServers: doc.STUNServers, Logger: l.Logger,
		Signaling: &engine.Signaling{RegionID: 0, Dial: engine.WebSocketDialer(tlsConf, headers)},
	})
	if err != nil {
		return nil, errors.New("start engine failed")
	}
	coordCtx, stop := context.WithCancel(context.WithoutCancel(ctx))
	if err := coordclient.Run(coordCtx, coordclient.Options{BaseURL: c.CoordinationURL, TLSConfig: tlsConf, Headers: headers, Logger: l.Logger}, e); err != nil {
		stop()
		_ = e.Close()
		return nil, errors.New("start coordination failed")
	}
	tr := &peer.Transport{Engine: e, Policy: policy, Resolve: func(host string) (protocol.NodeKey, string, bool) {
		return hostKey, doc.TLSPin, host == hostID
	}}
	return &liveSession{e: e, tr: tr, hostKey: hostKey, hostID: hostID, stop: stop}, nil
}

type liveSession struct {
	e       *engine.Engine
	tr      *peer.Transport
	hostKey protocol.NodeKey
	hostID  string
	stop    context.CancelFunc
}

func (s *liveSession) Path() string { return string(s.e.Path(s.hostKey).Class) }

// Do sends req over the engine's HTTP/3 transport to the host, whatever host name the URL carries.
func (s *liveSession) Do(req *http.Request) (*http.Response, error) {
	out := req.Clone(req.Context())
	out.URL.Scheme, out.URL.Host, out.Host = "https", s.hostID, s.hostID
	return (&http.Client{Transport: s.tr, CheckRedirect: refuseRedirect}).Do(out)
}

func (s *liveSession) Close() {
	s.stop()
	_ = s.tr.Close()
	_ = s.e.Close()
}
