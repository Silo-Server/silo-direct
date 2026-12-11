// Package silodirect carries Silo Direct media for one server and account.
//
// It is the Silo adapter over shunpike's generic device core: it reads Silo's
// capability document, maps enrollment results and problem codes, projects V3
// playback plans onto core routes, and encodes the core's status for the Kotlin and
// Swift clients as the JSON of contract v1. Every call that can fail returns an
// error whose text is a code (stale, closed, plan_not_runnable, invalid_argument,
// not_ready, internal), then optionally ": " and a detail that holds no header
// value, token or URL query.
package silodirect

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/darthShadow/shunpike/device"

	"github.com/Silo-Server/silo-direct/internal/capability"
	wireplan "github.com/Silo-Server/silo-direct/internal/plan"
	"github.com/Silo-Server/silo-direct/internal/redact"
)

// ticketHeader carries the enrollment ticket on every coordination request.
const ticketHeader = "Silo-Signaling-Ticket"

// probePath is the one route a probe opens.
const probePath = "/api/v2/playback/bandwidth-probe"

// core is the part of the device core that the facade uses. *device.Client
// implements it; a test passes a fake.
type core interface {
	SetHost(device.Host) error
	SetStrict(bool)
	SetLocalRoute(bool)
	SetCredential(requestID string, h http.Header, expires time.Time) error
	RefuseCredential(requestID, reason string) error
	RotateKey(requestID string) error
	NodeKey() []byte
	NoteIntent(device.Intent)
	Advise(context.Context) device.Advice
	OpenRoute(device.Route) ([]string, error)
	Abandon(id, reason string)
	CloseRoute(id string)
	RecordReading(device.Reading) error
	Comparison() device.Comparison
	Status() device.Status
	WaitChange(ctx context.Context, after int64) (int64, error)
	Close() error
}

// Client is one server and account's Direct media client.
type Client struct {
	core core
	base *url.URL
	// strict is the device's connection path: true for direct_only.
	strict atomic.Bool
	// seen is the newest Status generation the app has read or waited for.
	seen atomic.Int64

	mu     sync.Mutex
	plans  map[string]string // session ID to the plan ID open for it
	probes int               // numbers the probe routes
}

// New creates a client. It opens nothing on the network.
func New(c *Config) (*Client, error) {
	if c == nil {
		return nil, invalid("a config is required")
	}
	base, err := parseBase(c.BaseURL)
	if err != nil {
		return nil, err
	}
	if n := len(c.DeviceID); n < 1 || n > 128 {
		return nil, invalid("the device ID is 1 to 128 characters")
	}
	dcfg := device.Config{NodeKey: c.NodeKey}
	if c.Debug {
		// Each line names the device, so a log that two clients in one process write can be told apart.
		dcfg.Logger = slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelDebug})).With("device", c.DeviceID)
	}
	dc, err := device.New(dcfg)
	if err != nil {
		return nil, coded(err)
	}
	return newClient(dc, base), nil
}

func newClient(c core, base *url.URL) *Client {
	return &Client{core: c, base: base, plans: map[string]string{}}
}

// parseBase checks the saved base URL: an http or https URL with a host and no
// user information, query or fragment. A URL that is not https is accepted here;
// it never enrolls, because the capability check refuses it (rule 8).
func parseBase(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return nil, invalid("the base URL is an http or https URL with a host and no user information, query or fragment")
	}
	return u, nil
}

// Config holds what New needs.
type Config struct {
	BaseURL  string // the saved base URL; https only (rule 8)
	DeviceID string // the app's X-Silo-Device-Id value
	NodeKey  []byte // 32-byte node private key from the shim's store; empty makes a new one
	// Debug writes the engine's debug log (path discovery, endpoints, denied sends, rebinds), each line tagged with the device ID,
	// to standard error, which gomobile sends to logcat on Android. It is for diagnosing a device and holds addresses and node
	// IDs, so an app leaves it off; the Android and Apple classes do not offer it.
	Debug bool
}

// SetCapability takes the capability document, as fetched. A document that says
// Direct is unusable here, cannot be read, or holds an unusable value leaves the
// client with no host: every advice is regular until a usable document arrives.
func (c *Client) SetCapability(doc string) error {
	h, err := capability.Parse([]byte(doc), c.base)
	if err == nil {
		err = c.core.SetHost(h)
	}
	if err != nil {
		_ = c.core.SetHost(device.Host{})
	}
	return coded(err)
}

// SetConnectionPath takes "automatic" or "direct_only". Any other value is ignored.
func (c *Client) SetConnectionPath(path string) {
	switch path {
	case "automatic", "direct_only":
		c.strict.Store(path == "direct_only")
		c.core.SetStrict(path == "direct_only")
	default:
		slog.Warn("connection path ignored: it is automatic or direct_only")
	}
}

// connectionPath returns the device's connection path as enrollment names it.
func (c *Client) connectionPath() string {
	if c.strict.Load() {
		return "direct_only"
	}
	return "automatic"
}

// SetLocalRoute takes the app's Local route state.
func (c *Client) SetLocalRoute(active bool) { c.core.SetLocalRoute(active) }

// SetTicket answers an enroll action. ErrStale if the enroll action was superseded.
func (c *Client) SetTicket(enrollID, ticket string, expiresAtUnixMs int64) error {
	if ticket == "" {
		return invalid("the ticket is empty")
	}
	h := http.Header{}
	h.Set(ticketHeader, ticket)
	return coded(c.core.SetCredential(enrollID, h, time.UnixMilli(expiresAtUnixMs)))
}

// EnrollFailed takes the problem code of a failed enrollment. A node key that
// another device holds rotates the key; a device limit, a disabled capability or a
// session that cannot enroll holds advice regular; any other code leaves the enroll
// action pending, for the app to try again.
func (c *Client) EnrollFailed(enrollID, code string) error {
	switch code {
	case "direct_node_key_conflict":
		return coded(c.core.RotateKey(enrollID))
	case "direct_device_limit":
		return coded(c.core.RefuseCredential(enrollID, "device_limit"))
	case "capability_disabled", "permission_denied":
		return coded(c.core.RefuseCredential(enrollID, "capability_unavailable"))
	}
	if !c.pendingEnroll(enrollID) {
		return errStale
	}
	return nil
}

// pendingEnroll reports whether an enroll action with enrollID is pending.
func (c *Client) pendingEnroll(enrollID string) bool {
	for _, a := range c.core.Status().Actions {
		if a.Kind == device.ActionCredential && a.RequestID == enrollID {
			return true
		}
	}
	return false
}

// NoteIntent takes "detail" or "play". Any other kind is ignored.
func (c *Client) NoteIntent(kind string) {
	switch kind {
	case "detail":
		c.core.NoteIntent(device.IntentLikely)
	case "play":
		c.core.NoteIntent(device.IntentCommitted)
	}
}

// MediaTransport returns "direct" or "regular" for a start body. On an
// automatic device it returns at once. On a direct_only device it waits up to
// the readiness budget for a two-sided path. Call it off the main thread.
func (c *Client) MediaTransport() string {
	if c.core.Advise(context.Background()).Direct {
		return "direct"
	}
	return "regular"
}

// OpenPlan takes playback_plan JSON and returns PlanRoute JSON. A Direct plan comes
// back with loopback media URLs and executor "gateway"; a regular plan comes back
// as it came in, with executor "app" and the HTTP/1.1 advice of the moment. A plan
// that replaces another of the same session closes the earlier one.
func (c *Client) OpenPlan(plan string) (string, error) {
	opened, err := wireplan.Open(c.core, c.base, []byte(plan))
	if err != nil {
		return "", coded(err)
	}
	out := planRoute{Plan: opened.Plan, Executor: opened.Executor}
	// A direct_only device never plays a regular plan outside Local, and its advice
	// would wait for readiness, so it is read only on an automatic device.
	if opened.Executor == wireplan.ExecutorApp && !c.strict.Load() {
		out.RequireHTTP11 = c.core.Advise(context.Background()).RequireHTTP11
	}
	c.supersede(opened)
	b, err := json.Marshal(out)
	if err != nil {
		return "", errInternal
	}
	return string(b), nil
}

// supersede records opened as its session's plan and closes the plan it replaces.
func (c *Client) supersede(opened wireplan.Opened) {
	c.mu.Lock()
	prev, had := c.plans[opened.SessionID]
	c.plans[opened.SessionID] = opened.PlanID
	c.mu.Unlock()
	if had && prev != opened.PlanID {
		c.core.CloseRoute(prev)
	}
}

// ClosePlan ends one plan.
func (c *Client) ClosePlan(planID string) {
	c.mu.Lock()
	for session, id := range c.plans {
		if id == planID {
			delete(c.plans, session)
		}
	}
	c.mu.Unlock()
	c.core.CloseRoute(planID)
}

// OpenProbe waits for readiness and returns ProbeRoute JSON. The URL serves one GET
// of the speed-test route with exactly the size and media_transport=direct, and
// stops working when that GET ends or 10 s after the call. When no direct path is
// ready within the budget it returns not_ready, never a regular reading.
func (c *Client) OpenProbe(sizeBytes int64) (string, error) {
	if sizeBytes < 1 {
		return "", invalid("the probe size is positive")
	}
	c.mu.Lock()
	c.probes++
	id := "probe-" + strconv.Itoa(c.probes)
	c.mu.Unlock()
	urls, err := c.core.OpenRoute(device.Route{ID: id, Wait: true, Resources: []device.Resource{{
		Path: probePath, RawQuery: "size=" + strconv.FormatInt(sizeBytes, 10) + "&media_transport=direct", Query: device.QueryExact, OneShot: true,
	}}})
	if err != nil {
		return "", coded(err)
	}
	if len(urls) != 1 {
		return "", errInternal
	}
	b, err := json.Marshal(probeRoute{URL: urls[0]})
	if err != nil {
		return "", errInternal
	}
	return string(b), nil
}

// RecordReading takes a finished speed reading, Reading JSON.
func (c *Client) RecordReading(reading string) error {
	r, err := decodeReading(reading)
	if err != nil {
		return err
	}
	return coded(c.core.RecordReading(r))
}

// SpeedComparison returns Comparison JSON.
func (c *Client) SpeedComparison() string { return string(encodeComparison(c.core.Comparison())) }

// Status returns Status JSON, including pending actions.
func (c *Client) Status() string {
	st := c.core.Status()
	c.markSeen(st.Generation)
	return string(encodeStatus(st, c.connectionPath()))
}

// markSeen raises the newest generation the app has seen.
func (c *Client) markSeen(gen int64) {
	for {
		cur := c.seen.Load()
		if gen <= cur || c.seen.CompareAndSwap(cur, gen) {
			return
		}
	}
}

// WaitChange waits up to timeoutMs for a Status newer than the last one the app
// read or waited for, and returns the generation of the newest. After the wait
// ends with no change it returns the generation it had, and a nil error. A
// timeout of zero or less only reports the current generation. It returns closed
// after Close. It only wakes the app: Status holds the actions.
func (c *Client) WaitChange(timeoutMs int64) (int64, error) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(max(timeoutMs, 0))*time.Millisecond)
	defer cancel()
	gen, err := c.core.WaitChange(ctx, c.seen.Load())
	switch {
	case err == nil:
		c.markSeen(gen)
		return gen, nil
	case errors.Is(err, context.DeadlineExceeded):
		return gen, nil
	}
	return gen, coded(err)
}

// Close ends the client.
func (c *Client) Close() error { return coded(c.core.Close()) }

// NodeKey returns the node private key the client holds now, for the
// shim's secure store only. It never appears in an action, a log or a
// request.
func (c *Client) NodeKey() []byte { return c.core.NodeKey() }

// SetPlatform installs the process-wide platform state, PlatformState JSON
// (E2). A malformed value leaves the previous state and is logged.
func SetPlatform(state string) {
	if err := device.SetPlatformJSON(state); err != nil {
		slog.Warn("platform state refused", "error", redact.Error(err))
	}
}

// TrustVerifier checks a server chain with the platform's trust for host,
// the hostname of the URL being dialed. chainDER is the chain's DER
// certificates concatenated, leaf first.
type TrustVerifier interface {
	Verify(host string, chainDER []byte) error
}

// SetTrustVerifier installs the process-wide verifier. Android only.
func SetTrustVerifier(v TrustVerifier) {
	if v == nil {
		device.SetTrustVerifier(nil)
		return
	}
	device.SetTrustVerifier(v.Verify)
}
