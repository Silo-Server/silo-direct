// Package silodirect carries Silo Direct media for one server and account.
//
// It is the Silo adapter over shunpike's generic device core: it reads Silo's
// capability document, maps enrollment results and problem codes, projects V3
// playback plans onto core routes, and encodes the core's status for the Kotlin and
// Swift clients as the JSON of contract v2. Every call that can fail returns an
// error whose text is JSON, {"code":"<code>","detail":"<detail>"} (the codes are
// stale, closed, plan_not_runnable, invalid_argument, not_ready, cancelled and
// internal), with no detail member when there is none; a detail holds no header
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
	"github.com/Silo-Server/silo-direct/internal/mediaauth"
	wireplan "github.com/Silo-Server/silo-direct/internal/plan"
	"github.com/Silo-Server/silo-direct/internal/redact"
)

// ticketHeader carries the enrollment ticket on every coordination request and on
// the automatic speed check's requests on the regular path.
const ticketHeader = "Silo-Signaling-Ticket"

// probePath is the one route a probe opens.
const probePath = "/api/v2/playback/bandwidth-probe"

// core is the part of the device core that the facade uses. *device.Client
// implements it; a test passes a fake.
type core interface {
	SetHost(device.Host) error
	RefreshHost(device.Host) error
	SetStrict(bool)
	SetLocalRoute(bool)
	SetBackgroundActive(bool)
	SetKeepWarm(bool)
	SetCredential(requestID string, h http.Header, expires time.Time) error
	RefuseCredential(requestID, reason string) error
	DeferCredential(requestID string) error
	RetryEnrollment()
	RotateKey(requestID string) error
	NodeKey() []byte
	NoteIntent(device.Intent)
	Advise(context.Context) device.Advice
	AwaitPath(context.Context) error
	StageRoute(ctx context.Context, r device.Route) (wireplan.Staged, error)
	FailOpen(id, reason string) device.RouteRef
	CloseRoute(device.RouteRef)
	DismissAction(actionID, routeID string) error
	SetRouteHeaders(ref device.RouteRef, h http.Header, resources []http.Header) error
	Status() device.Status
	WaitChange(ctx context.Context, after int64) (int64, error)
	Close() error
}

// realCore is the device core as the facade's core interface wants it: StageRoute
// returns the plan package's Staged, which *device.Staged satisfies.
type realCore struct{ *device.Client }

func (r realCore) StageRoute(ctx context.Context, rt device.Route) (wireplan.Staged, error) {
	s, err := r.Client.StageRoute(ctx, rt)
	if err != nil {
		return nil, err
	}
	return s, nil
}

// Client is one server and account's Direct media client.
type Client struct {
	core core
	base *url.URL
	// strict is the device's connection path: true for direct_only.
	strict atomic.Bool
	// seen is the newest Status generation the app has read or waited for.
	seen atomic.Int64
	// closed is set when Close begins; calls that start after it return closed.
	closed atomic.Bool
	// calls tracks the calls an app can cancel.
	calls *calls
	// deviceID is the value of the X-Silo-Device-Id header on every media and probe request.
	deviceID string
	// tickets signs the automatic speed check's requests on the regular path.
	tickets *ticketCache

	// mu is the session lock: it guards every field below and is held across a plan's
	// activation, so the swap of a session's live open is one step. It sits above the
	// core's locks: the facade calls the core under it, and the core never calls back.
	mu       sync.Mutex
	staged   map[string]*planOpen         // handle to a staged plan that nothing activated yet
	live     map[string]*planOpen         // handle to an open that is live
	sessions map[string]*planOpen         // session ID to the open that is live for it
	failed   map[string][]device.RouteRef // session ID to the opens that failed and wait for a successor
	probes   int                          // numbers the probe routes
	// activations counts the plans activated, so a failed open can tell whether a successor went live while the core raised its action.
	activations uint64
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
	if err := mediaauth.DeviceID(c.DeviceID); err != nil {
		return nil, invalid(err.Error())
	}
	tickets := &ticketCache{}
	dcfg := device.Config{NodeKey: c.NodeKey, RegularAuth: tickets.authorize}
	if c.Debug {
		// Each line names the device, so a log that two clients in one process write can be told apart.
		dcfg.Logger = slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelDebug})).With("device", c.DeviceID)
	}
	dc, err := device.New(dcfg)
	if err != nil {
		return nil, coded(err)
	}
	// An unpaced Direct stream of an automatic client that runs below what its video
	// needs leaves Direct once a check finds the regular path fast enough. The check
	// sends data, so it runs on unmetered networks only.
	dc.SetSpeedWatch(true, false)
	return newClient(realCore{dc}, base, c.DeviceID, tickets), nil
}

func newClient(c core, base *url.URL, deviceID string, tickets *ticketCache) *Client {
	return &Client{
		core: c, base: base, deviceID: deviceID, tickets: tickets, calls: newCalls(),
		staged: map[string]*planOpen{}, live: map[string]*planOpen{}, sessions: map[string]*planOpen{}, failed: map[string][]device.RouteRef{},
	}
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
	DeviceID string // the app's X-Silo-Device-Id value, which the gateway sends on Direct media and probe requests
	NodeKey  []byte // 32-byte node private key from the shim's store; empty makes a new one
	// Debug writes the engine's debug log (path discovery, endpoints, denied sends, rebinds), each line tagged with the device ID,
	// to standard error, which gomobile sends to logcat on Android. It is for diagnosing a device and holds addresses and node
	// IDs, so an app leaves it off; the Android and Apple classes do not offer it.
	Debug bool
}

// SetCapability takes the capability document, as fetched. A document that says
// Direct is unusable here, cannot be read, or holds an unusable value leaves the
// client with no host: every advice is regular until a usable document arrives.
// Every call ends a credential refusal.
func (c *Client) SetCapability(doc string) error { return c.applyCapability(doc, c.core.SetHost) }

// RefreshCapability takes a capability document fetched again for the same
// sign-in: on foreground, a profile change, an invalidation event or a
// refresh_capability action. It applies the document as SetCapability does,
// except that a credential refusal and the enrollment back-off hold while the
// document names the same Direct server details and availability.
func (c *Client) RefreshCapability(doc string) error {
	if c.closed.Load() {
		return errClosed
	}
	return c.applyCapability(doc, c.core.RefreshHost)
}

// applyCapability parses doc and gives the host to apply, which is the core's SetHost or
// RefreshHost. A document that cannot be applied leaves the client with no host.
func (c *Client) applyCapability(doc string, apply func(device.Host) error) error {
	h, err := capability.Parse([]byte(doc), c.base)
	if err == nil {
		err = apply(h)
	}
	if err != nil {
		_ = apply(device.Host{})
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

// SetBackgroundActive takes this client's claim that the app still has work for it
// while the app is in the background, such as media it plays or downloads there.
// While the claim holds, the client keeps its gateway listener and engine; another
// client's claim does not keep this one. Close drops the claim.
func (c *Client) SetBackgroundActive(active bool) { c.core.SetBackgroundActive(active) }

// SetKeepWarm takes whether the app wants the engine kept running for this
// client: on while the app is in the foreground and this client's account is
// in use, off otherwise. The bundle stops applying it under low power, on the
// Local route, while a refusal holds, after a refresh_capability action until
// a new document arrives, and on a network that blocks UDP.
func (c *Client) SetKeepWarm(on bool) { c.core.SetKeepWarm(on) }

// SetTicket answers an enroll action. ErrStale if the enroll action was superseded.
// The client keeps a ticket the core takes, in memory only, for the automatic speed
// check, until a newer one replaces it or Close.
func (c *Client) SetTicket(enrollID, ticket string, expiresAtUnixMs int64) error {
	c.tickets.mu.Lock()
	defer c.tickets.mu.Unlock()
	if c.closed.Load() {
		return errClosed
	}
	if ticket == "" {
		return invalid("the ticket is empty")
	}
	h := http.Header{}
	h.Set(ticketHeader, ticket)
	if err := c.core.SetCredential(enrollID, h, time.UnixMilli(expiresAtUnixMs)); err != nil {
		return coded(err)
	}
	c.tickets.ticket = ticket
	return nil
}

// ticketCache holds the enrollment ticket the core took last.
type ticketCache struct {
	// mu is held across the core's SetCredential and the store of the ticket, so two
	// calls cannot leave the core with one ticket and the cache with the other.
	mu     sync.Mutex
	ticket string
}

var errNoTicket = errors.New("no enrollment ticket")

// authorize is the core's device.Config.RegularAuth: it adds the ticket, and nothing
// else, to one speed test request on the regular path.
func (t *ticketCache) authorize(r *http.Request) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.ticket == "" {
		return errNoTicket
	}
	r.Header.Set(ticketHeader, t.ticket)
	return nil
}

func (t *ticketCache) clear() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.ticket = ""
}

// EnrollFailed takes the problem code of a failed enrollment. A node key that
// another device holds rotates the key; a device limit, a disabled capability or a
// session that cannot enroll holds advice regular until SetCapability, a
// RefreshCapability document that changes the server's Direct details or
// availability, or a change of connection path; RetryEnrollment also ends a device
// limit or a disabled capability, and leaves an expired session, which says so. Any
// other code, or none, retires the request and the bundle asks again after a
// back-off. ErrStale if the request was superseded.
func (c *Client) EnrollFailed(enrollID, code string) error {
	switch code {
	case "direct_node_key_conflict":
		return coded(c.core.RotateKey(enrollID))
	case "direct_device_limit":
		return coded(c.core.RefuseCredential(enrollID, "device_limit"))
	case "capability_disabled", "permission_denied":
		return coded(c.core.RefuseCredential(enrollID, "capability_unavailable"))
	case "session_expired":
		return coded(c.core.RefuseCredential(enrollID, "session_expired"))
	}
	return coded(c.core.DeferCredential(enrollID))
}

// RetryEnrollment ends a device_limit or capability_unavailable refusal and
// the enrollment back-off's doubling, for a start or speed test the user asked
// for, never for autoplay or on a timer. It leaves a session_expired refusal,
// which SetCapability after a new sign-in ends. The next enrollment still waits
// at least 5 s after the last deferred one. It does nothing after Close.
func (c *Client) RetryEnrollment() {
	if c.core.Status().Refusal == "session_expired" {
		return
	}
	c.core.RetryEnrollment()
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

// MediaTransport returns TransportAdvice JSON for a start body: the transport
// ("direct" or "regular"), the reason a device that is not Direct is not, and stop,
// which is true when a direct_only device found neither a Direct path nor a Local
// route and must not start or replan. On an automatic device it returns at once. On a
// direct_only device it waits for enrollment and a two-sided path, up to the strict
// start budget. callID names the call for Cancel; it returns cancelled when a Cancel
// ends the wait, and closed after Close. Call it off the main thread.
func (c *Client) MediaTransport(callID int64) (string, error) {
	if c.closed.Load() {
		return "", errClosed
	}
	ctx, end, err := c.calls.begin(callID)
	if err != nil {
		return "", err
	}
	defer end()
	adv := c.core.Advise(ctx)
	switch {
	case c.closed.Load():
		return "", errClosed
	case ctx.Err() != nil:
		return "", errCancelled
	}
	out := transportAdvice{MediaTransport: "regular", Reason: rename(adviceReasons, adv.Reason), Stop: adv.Stop}
	if adv.Direct {
		out.MediaTransport = "direct"
	}
	b, err := json.Marshal(out)
	if err != nil {
		return "", errInternal
	}
	return string(b), nil
}

// AwaitPath waits, on an automatic device, for the bundle's search for a direct
// path, and counts as a play intent. It returns nil once a start can be encoded:
// the path is ready, the search ended or ran out, or no search can run. On a
// direct_only device, and while the app is in the background, it returns at
// once. callID names the call for Cancel; it returns cancelled when a Cancel
// ends the wait, and closed after Close. Call it off the main thread.
func (c *Client) AwaitPath(callID int64) error {
	if c.closed.Load() {
		return errClosed
	}
	ctx, end, err := c.calls.begin(callID)
	if err != nil {
		return err
	}
	defer end()
	err = c.core.AwaitPath(ctx)
	switch {
	case c.closed.Load():
		return errClosed
	case ctx.Err() != nil:
		return errCancelled
	}
	return coded(err)
}

// Cancel ends the call that holds callID: a waiting call returns cancelled. A Cancel
// that arrives before its call starts makes that call return cancelled as soon as it
// starts, and is forgotten after half a minute.
func (c *Client) Cancel(callID int64) { c.calls.cancel(callID) }

// OpenProbe waits for readiness and returns ProbeRoute JSON. The URL serves one GET
// of the speed-test route with exactly the size and media_transport=direct, and
// stops working when that GET ends or 10 s after OpenProbe returns. When no direct path is
// ready within the budget it returns not_ready, never a regular reading. callID names
// the call for Cancel, which ends the wait with cancelled. authorization is
// MediaAuthorization JSON: the gateway sends its bearer and the device ID on the probe's
// one request, and no stream headers.
func (c *Client) OpenProbe(callID int64, sizeBytes int64, authorization string) (string, error) {
	if c.closed.Load() {
		return "", errClosed
	}
	if sizeBytes < 1 {
		return "", invalid("the probe size is positive")
	}
	auth, err := parseAuthorization(authorization)
	if err != nil {
		return "", err
	}
	ctx, end, err := c.calls.begin(callID)
	if err != nil {
		return "", err
	}
	defer end()
	c.mu.Lock()
	c.probes++
	id := "probe-" + strconv.Itoa(c.probes)
	c.mu.Unlock()
	st, err := c.core.StageRoute(ctx, device.Route{ID: id, Wait: true, Headers: c.routeHeaders(auth), Resources: []device.Resource{{
		Path: probePath, RawQuery: "size=" + strconv.FormatInt(sizeBytes, 10) + "&media_transport=direct", Query: device.QueryExact, OneShot: true,
	}}})
	if err != nil {
		return "", coded(err)
	}
	urls := st.URLs()
	if len(urls) != 1 {
		st.Discard()
		return "", errInternal
	}
	// A Cancel that came while the stage was made ends the probe before its URL serves,
	// as StagePlan does before it registers a stage.
	if ctx.Err() != nil {
		st.Discard()
		return "", errCancelled
	}
	if err := st.Activate(); err != nil {
		st.Discard()
		return "", coded(err)
	}
	b, err := json.Marshal(probeRoute{URL: urls[0]})
	if err != nil {
		return "", errInternal
	}
	return string(b), nil
}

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

// Close ends the client. It drops every staged plan, forgets every open and the ticket.
func (c *Client) Close() error {
	c.closed.Store(true)
	// Released before the core closes: the core waits for a running speed check, which takes this lock to sign a request.
	c.tickets.clear()
	c.mu.Lock()
	var stages []*planOpen
	for _, o := range c.staged {
		stages = append(stages, o)
	}
	clear(c.staged)
	clear(c.live)
	clear(c.sessions)
	clear(c.failed)
	c.mu.Unlock()
	for _, o := range stages {
		o.staged.Discard()
	}
	return coded(c.core.Close())
}

// NodeKey returns the node private key the client holds now, for the
// shim's secure store only. It never appears in an action, a log or a
// request.
func (c *Client) NodeKey() []byte { return c.core.NodeKey() }

// SetPlatform installs the process-wide platform state, PlatformState JSON of
// the contract's schema. A malformed value leaves the previous state and is logged.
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

// SocketBinder binds a socket to the unmetered network. Bind returns an error when
// there is none, which fails the dial, and it does not close fd.
type SocketBinder interface {
	Bind(fd int) error
}

// SetSocketBinder installs the process-wide socket binder, which keeps the automatic
// speed check off metered data. Android only: with none installed, a check there
// sends nothing.
func SetSocketBinder(b SocketBinder) {
	if b == nil {
		device.SetSocketBinder(nil)
		return
	}
	device.SetSocketBinder(b.Bind)
}
