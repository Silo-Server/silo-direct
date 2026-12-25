package silodirect

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/darthShadow/shunpike/coordination/protocol"
	"github.com/darthShadow/shunpike/device"
	"github.com/darthShadow/shunpike/engine"
	"github.com/santhosh-tekuri/jsonschema/v6"

	wireplan "github.com/Silo-Server/silo-direct/internal/plan"
)

const (
	testDevice = "test-device"
	// testAuth is a media authorization with the bearer BEARERTOKEN and no stream headers.
	testAuth = `{"bearer":"BEARERTOKEN"}`
)

const nodeKeyText = "nodekey:0102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f20"

// fakeCore stands in for the device core: it records what the facade asks and
// answers what a test sets.
type fakeCore struct {
	mu          sync.Mutex                      // guards routes and staged, which a stage call on another goroutine appends to
	stageFn     func(ctx context.Context) error // runs in StageRoute after the route is recorded
	stageDone   func()                          // runs in StageRoute once the stage exists, before it returns
	failFn      func()                          // runs in FailOpen after the failure action is raised, before the ref returns
	serving     map[string]uint64               // route ID to the serial of the open that serves it
	dismissed   [][2]string
	dismissErr  error
	headerSets  []headerSet
	headersErr  error
	closeFn     func() // runs in Close
	hosts       []device.Host
	hostErr     error
	strict      []bool
	background  []bool
	credentials []http.Header
	credID      string
	credErr     error
	refused     [][2]string
	deferred    []string
	deferErr    error
	rotated     []string
	intents     []device.Intent
	advice      device.Advice
	adviseFn    func(context.Context) device.Advice
	routes      []device.Route
	routeURLs   []string
	routeErr    error
	staged      []*fakeStaged
	failedOpens [][2]string
	closed      []device.RouteRef
	status      device.Status
	waitErr     error
}

func (f *fakeCore) SetHost(h device.Host) error { f.hosts = append(f.hosts, h); return f.hostErr }
func (f *fakeCore) RefreshHost(h device.Host) error {
	f.hosts = append(f.hosts, h)
	return f.hostErr
}
func (f *fakeCore) SetStrict(s bool)                { f.strict = append(f.strict, s) }
func (f *fakeCore) SetLocalRoute(bool)              {}
func (f *fakeCore) SetBackgroundActive(b bool)      { f.background = append(f.background, b) }
func (f *fakeCore) SetKeepWarm(bool)                {}
func (f *fakeCore) RetryEnrollment()                {}
func (f *fakeCore) AwaitPath(context.Context) error { return nil }
func (f *fakeCore) SetCredential(id string, h http.Header, _ time.Time) error {
	f.credID = id
	f.credentials = append(f.credentials, h)
	return f.credErr
}
func (f *fakeCore) RefuseCredential(id, reason string) error {
	f.refused = append(f.refused, [2]string{id, reason})
	return nil
}
func (f *fakeCore) DeferCredential(id string) error {
	f.deferred = append(f.deferred, id)
	return f.deferErr
}
func (f *fakeCore) RotateKey(id string) error  { f.rotated = append(f.rotated, id); return nil }
func (f *fakeCore) NodeKey() []byte            { return make([]byte, 32) }
func (f *fakeCore) NoteIntent(i device.Intent) { f.intents = append(f.intents, i) }
func (f *fakeCore) Advise(ctx context.Context) device.Advice {
	if f.adviseFn != nil {
		return f.adviseFn(ctx)
	}
	return f.advice
}

// fakeStaged is a staged route that records what the facade does with it.
type fakeStaged struct {
	core      *fakeCore
	ref       device.RouteRef
	urls      []string
	regular   bool
	activated bool
	discarded bool
	err       error // what Activate returns
}

func (s *fakeStaged) Ref() device.RouteRef { return s.ref }
func (s *fakeStaged) URLs() []string       { return s.urls }
func (s *fakeStaged) Discard()             { s.discarded = true }

// Activate makes the open serve its ID, as the core does: a Direct open serves from now
// on and revokes whatever served the ID; a Regular open only revokes it.
func (s *fakeStaged) Activate() error {
	s.activated = true
	if s.err != nil {
		return s.err
	}
	s.core.mu.Lock()
	defer s.core.mu.Unlock()
	if s.core.serving == nil {
		s.core.serving = map[string]uint64{}
	}
	delete(s.core.serving, s.ref.ID)
	if !s.regular {
		s.core.serving[s.ref.ID] = s.ref.Serial
	}
	return nil
}

// servingRef reports whether the open ref serves its ID now.
func (f *fakeCore) servingRef(ref device.RouteRef) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.serving[ref.ID] == ref.Serial && ref.Serial != 0
}

// StageRoute serials each stage from 1 in call order and gives it routeURLs.
func (f *fakeCore) StageRoute(ctx context.Context, r device.Route) (wireplan.Staged, error) {
	f.mu.Lock()
	f.routes = append(f.routes, r)
	f.mu.Unlock()
	if f.stageFn != nil {
		if err := f.stageFn(ctx); err != nil {
			return nil, err
		}
	}
	if f.routeErr != nil {
		return nil, f.routeErr
	}
	f.mu.Lock()
	st := &fakeStaged{core: f, ref: device.RouteRef{ID: r.ID, Serial: uint64(len(f.staged) + 1)}, urls: f.routeURLs, regular: r.Regular}
	f.staged = append(f.staged, st)
	f.mu.Unlock()
	if f.stageDone != nil {
		f.stageDone()
	}
	return st, nil
}

// FailOpen serials a failed open from 1000, apart from the stages' serials. failFn runs
// once the failure action is raised and before the open's ref returns, the gap in which
// a call on another goroutine can act.
func (f *fakeCore) FailOpen(id, reason string) device.RouteRef {
	f.failedOpens = append(f.failedOpens, [2]string{id, reason})
	ref := device.RouteRef{ID: id, Serial: uint64(1000 + len(f.failedOpens))}
	if f.failFn != nil {
		f.failFn()
	}
	return ref
}
func (f *fakeCore) CloseRoute(ref device.RouteRef) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closed = append(f.closed, ref)
	if f.serving[ref.ID] == ref.Serial {
		delete(f.serving, ref.ID)
	}
}

// headerSet is one SetRouteHeaders call.
type headerSet struct {
	ref       device.RouteRef
	h         http.Header
	resources []http.Header
}

func (f *fakeCore) SetRouteHeaders(ref device.RouteRef, h http.Header, resources []http.Header) error {
	f.headerSets = append(f.headerSets, headerSet{ref, h.Clone(), resources})
	return f.headersErr
}
func (f *fakeCore) DismissAction(actionID, routeID string) error {
	f.dismissed = append(f.dismissed, [2]string{actionID, routeID})
	return f.dismissErr
}
func (f *fakeCore) Status() device.Status { return f.status }
func (f *fakeCore) WaitChange(ctx context.Context, after int64) (int64, error) {
	if f.waitErr != nil {
		return 0, f.waitErr
	}
	if f.status.Generation > after {
		return f.status.Generation, nil
	}
	<-ctx.Done()
	return after, ctx.Err()
}
func (f *fakeCore) Close() error {
	if f.closeFn != nil {
		f.closeFn()
	}
	return nil
}

func testBase(t *testing.T) *url.URL {
	t.Helper()
	u, err := url.Parse("https://example.com")
	if err != nil {
		t.Fatal(err)
	}
	return u
}

// testPin is a TLS pin as Silo sends it: the base64 of a SHA-256 digest. The real core refuses anything else.
var testPin = base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{0x5a}, 32))

// idleStatus is what the real core reports with nothing happening: it always fills the engine, path and advice
// (shunpike device.Client.statusLocked), and the contract's enums have no empty value for them.
func idleStatus() device.Status {
	return device.Status{Engine: "off", Path: "regular", Advice: "regular"}
}

func newTestClient(t *testing.T) (*Client, *fakeCore) {
	t.Helper()
	f := &fakeCore{status: idleStatus()}
	return newClient(f, testBase(t), testDevice, &ticketCache{}), f
}

// check validates js against one definition of contract/v2.schema.json.
func check(t *testing.T, def string, js []byte) {
	t.Helper()
	if err := schemaAccepts(t, def, string(js)); err != nil {
		t.Errorf("%s does not match the schema: %v\n%s", def, err, js)
	}
}

// schemaAccepts returns why js does not match one definition of contract/v2.schema.json, or nil.
func schemaAccepts(t *testing.T, def string, js string) error {
	t.Helper()
	raw, err := os.ReadFile("../contract/v2.schema.json")
	if err != nil {
		t.Fatal(err)
	}
	var head struct {
		ID string `json:"$id"`
	}
	if err := json.Unmarshal(raw, &head); err != nil || head.ID == "" {
		t.Fatalf("the schema has no $id: %v", err)
	}
	doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	c := jsonschema.NewCompiler()
	if err := c.AddResource(head.ID, doc); err != nil {
		t.Fatal(err)
	}
	s, err := c.Compile(head.ID + "#/$defs/" + def)
	if err != nil {
		t.Fatal(err)
	}
	inst, err := jsonschema.UnmarshalJSON(strings.NewReader(js))
	if err != nil {
		t.Fatalf("%s: not JSON: %v: %s", def, err, js)
	}
	return s.Validate(inst)
}

func allActions() []device.Action {
	return []device.Action{
		{Kind: device.ActionCredential, ID: "a1", Generation: 3, RequestID: "r1", Reason: "policy_changed", NodeKey: nodeKeyText},
		{Kind: device.ActionRefused, ID: "a2", Generation: 3, Op: "register", Status: 409},
		{Kind: device.ActionFallback, ID: "a3", Generation: 4, RouteID: "plan:p1", Reason: "path_lost", RequireHTTP11: true},
		{Kind: device.ActionStop, ID: "a4", Generation: 4, RouteID: "plan:p2", Reason: "no_path"},
		{Kind: device.ActionReopen, ID: "a5", Generation: 5, RouteIDs: []string{"plan:p1", "plan:p4"}},
	}
}

func TestStatusEncodingMatchesTheSchema(t *testing.T) {
	c, f := newTestClient(t)
	f.status = device.Status{Generation: 5, Engine: "active", Path: "direct", Advice: "regular", AdviceReason: "no_credential", Offered: true, Refusal: "device_limit", Enrolled: true, Facts: []string{"udp_blocked", "udp_slow", "direct_unavailable", "local_network_denied"}, Actions: allActions()}
	c.SetConnectionPath("direct_only")
	out := c.Status()
	check(t, "Status", []byte(out))
	var got struct {
		AdviceReason string `json:"advice_reason"`
		Offered      bool
		Refusal      string
		Enrolled     bool
		Actions      []map[string]any
	}
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatal(err)
	}
	if got.AdviceReason != "not_enrolled" {
		t.Errorf("advice_reason is %q, want not_enrolled", got.AdviceReason)
	}
	if !got.Offered || got.Refusal != "device_limit" || !got.Enrolled {
		t.Errorf("offered %v refusal %q enrolled %v, want true, device_limit and true", got.Offered, got.Refusal, got.Enrolled)
	}
	wantTypes := []string{"enroll", "refresh_capability", "replan", "stop_direct_only", "reopen_plans"}
	for i, a := range got.Actions {
		if a["type"] != wantTypes[i] {
			t.Errorf("action %d has type %v, want %s", i, a["type"], wantTypes[i])
		}
	}
	enroll := got.Actions[0]
	if enroll["enroll_id"] != "r1" || enroll["reason"] != "connection_path_changed" || enroll["connection_path"] != "direct_only" || enroll["node_key"] != nodeKeyText {
		t.Errorf("the enroll action is %v", enroll)
	}
	if got.Actions[2]["media_transport"] != "regular" || got.Actions[2]["plan_id"] != "plan:p1" {
		t.Errorf("the replan action is wrong: %v", got.Actions[2])
	}
}

func TestAdviceAndCredentialReasonsAreRenamed(t *testing.T) {
	cases := map[string]string{
		"no_credential": "not_enrolled", "host_unavailable": "capability_unavailable",
		"device_limit": "device_limit", "local_route": "local_route",
		"udp_blocked": "udp_blocked", "udp_slow": "udp_slow", "direct_unavailable": "direct_unavailable",
		"path_unconfirmed": "path_unconfirmed", "path_not_found": "path_not_found", "": "",
	}
	for in, want := range cases {
		c, f := newTestClient(t)
		f.status = idleStatus()
		f.status.AdviceReason = in
		var got struct {
			AdviceReason string `json:"advice_reason"`
		}
		out := c.Status()
		check(t, "Status", []byte(out))
		if err := json.Unmarshal([]byte(out), &got); err != nil || got.AdviceReason != want {
			t.Errorf("core reason %q encodes as %q, want %q (%v)", in, got.AdviceReason, want, err)
		}
	}
	for _, reason := range []string{"missing", "renew", "invalid_token", "key_rotated"} {
		st := idleStatus()
		st.Actions = []device.Action{{Kind: device.ActionCredential, ID: "a", RequestID: "r", Reason: reason, NodeKey: nodeKeyText}}
		out := encodeStatus(st, "automatic")
		check(t, "Status", out)
		if !bytes.Contains(out, []byte(`"reason":"`+reason+`"`)) {
			t.Errorf("credential reason %q changed: %s", reason, out)
		}
	}
}

func TestFactsAndActionsAreArraysNeverNull(t *testing.T) {
	c, _ := newTestClient(t)
	out := c.Status()
	check(t, "Status", []byte(out))
	if !strings.Contains(out, `"facts":[]`) || !strings.Contains(out, `"actions":[]`) {
		t.Errorf("an empty status must carry empty arrays: %s", out)
	}
	if got := string(encodeStatus(device.Status{Actions: []device.Action{{Kind: device.ActionReopen, ID: "a", RouteIDs: nil}}}, "automatic")); !strings.Contains(got, `"plan_ids":[]`) {
		t.Errorf("reopen_plans.plan_ids must be an array: %s", got)
	}
}

func capabilityDoc(t *testing.T, edit func(d map[string]any)) string {
	t.Helper()
	d := map[string]any{
		"state": "available", "allowed": true, "protocol_revision": protocol.Revision,
		"coordination_url": "/api/v2/direct/coordination", "tls_pin": testPin, "stun_servers": []string{"stun.example.com:3478"},
		"speed_test_url": "/api/v2/playback/speed-test", "ack_decimation": true, "receive_window_mib": 8,
		"hosts": []map[string]any{{"host_id": "api", "state": "available", "node_key": nodeKeyText}},
	}
	if edit != nil {
		edit(d)
	}
	b, err := json.Marshal(d)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestCapabilityDocumentBecomesTheHost(t *testing.T) {
	c, f := newTestClient(t)
	if err := c.SetCapability(capabilityDoc(t, nil)); err != nil {
		t.Fatal(err)
	}
	var key protocol.NodeKey
	if err := key.UnmarshalText([]byte(nodeKeyText)); err != nil {
		t.Fatal(err)
	}
	yes := true
	want := device.Host{
		Available: true, Origin: "https://example.com", CoordinationURL: "https://example.com/api/v2/direct/coordination",
		NodeKey: key, TLSPin: testPin, STUNServers: []string{"stun.example.com:3478"}, ACKDecimation: &yes, ReceiveWindowMiB: 8,
		SpeedTestURL: "https://example.com/api/v2/playback/speed-test", StopOn: []int{409},
	}
	if len(f.hosts) != 1 || !reflect.DeepEqual(f.hosts[0], want) {
		t.Errorf("SetHost got %+v, want one %+v", f.hosts, want)
	}
	// A server with no speed test names no URL, and its host is used as before.
	if err := c.SetCapability(capabilityDoc(t, func(d map[string]any) { delete(d, "speed_test_url") })); err != nil {
		t.Fatal(err)
	}
	want.SpeedTestURL = ""
	if len(f.hosts) != 2 || !reflect.DeepEqual(f.hosts[1], want) {
		t.Errorf("SetHost got %+v, want %+v after a document with no speed test URL", f.hosts, want)
	}
}

func TestADocumentThatSaysNoDirectLeavesNoHost(t *testing.T) {
	cases := map[string]func(d map[string]any){
		"not available":    func(d map[string]any) { d["state"] = "disabled" },
		"not allowed":      func(d map[string]any) { d["allowed"] = false },
		"unknown revision": func(d map[string]any) { d["protocol_revision"] = "9999" },
		"api host missing": func(d map[string]any) { d["hosts"] = []map[string]any{} },
		"api host not up": func(d map[string]any) {
			d["hosts"] = []map[string]any{{"host_id": "api", "state": "unavailable", "node_key": nodeKeyText}}
		},
	}
	for name, edit := range cases {
		c, f := newTestClient(t)
		if err := c.SetCapability(capabilityDoc(t, edit)); err != nil {
			t.Errorf("%s: %v, want nil", name, err)
		}
		if len(f.hosts) != 1 || !reflect.DeepEqual(f.hosts[0], device.Host{}) {
			t.Errorf("%s: SetHost got %+v, want the zero host once", name, f.hosts)
		}
	}
	// An http base URL never enrolls (rule 8).
	f := &fakeCore{}
	c := newClient(f, &url.URL{Scheme: "http", Host: "example.com"}, testDevice, &ticketCache{})
	if err := c.SetCapability(capabilityDoc(t, nil)); err != nil || len(f.hosts) != 1 || f.hosts[0].Available {
		t.Errorf("an http base gave %v and hosts %+v, want the zero host", err, f.hosts)
	}
}

func TestAnUnusableDocumentFailsClosedWithInvalidArgument(t *testing.T) {
	cases := map[string]string{
		"not JSON": "{",
		"bad node key": capabilityDoc(t, func(d map[string]any) {
			d["hosts"] = []map[string]any{{"host_id": "api", "state": "available", "node_key": "nodekey:zz"}}
		}),
		"coordination reference": capabilityDoc(t, func(d map[string]any) { d["coordination_url"] = "//evil.example.net/x" }),
		"coordination http":      capabilityDoc(t, func(d map[string]any) { d["coordination_url"] = "http://example.com/x" }),
	}
	for name, doc := range cases {
		c, f := newTestClient(t)
		err := c.SetCapability(doc)
		if errCode(err) != "invalid_argument" {
			t.Errorf("%s: error %v, want invalid_argument", name, err)
		}
		if len(f.hosts) != 1 || !reflect.DeepEqual(f.hosts[0], device.Host{}) {
			t.Errorf("%s: SetHost got %+v, want the zero host", name, f.hosts)
		}
	}
	c, f := newTestClient(t)
	f.hostErr = errors.New("boom https://x.example/?st=SECRET")
	err := c.SetCapability(capabilityDoc(t, nil))
	if errCode(err) != "internal" {
		t.Errorf("a core failure gave %v, want internal with no detail", err)
	}
	if len(f.hosts) != 2 || !reflect.DeepEqual(f.hosts[1], device.Host{}) {
		t.Errorf("after the core failed the facade must clear the host: %+v", f.hosts)
	}
}

func TestSetTicketCarriesTheSigningHeaderAndNoMore(t *testing.T) {
	c, f := newTestClient(t)
	// checkSigns runs the hook that signs a speed check on the regular path: it adds the ticket want and no other header,
	// or, with want empty, fails and adds nothing.
	checkSigns := func(when, want string) {
		t.Helper()
		r, err := http.NewRequest(http.MethodGet, "https://example.com/speed-test/ping", http.NoBody)
		if err != nil {
			t.Fatal(err)
		}
		err = c.tickets.authorize(r)
		wantHeader := http.Header{}
		if want != "" {
			wantHeader = http.Header{"Silo-Signaling-Ticket": {want}}
		}
		if (err == nil) != (want != "") || !reflect.DeepEqual(r.Header, wantHeader) {
			t.Errorf("%s: the hook gave %v and header %v, want the ticket %q", when, err, r.Header, want)
		}
	}
	checkSigns("before enrollment", "")
	if err := c.SetTicket("r1", "TICKET", time.Now().Add(time.Hour).UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if f.credID != "r1" || len(f.credentials) != 1 || !reflect.DeepEqual(f.credentials[0], http.Header{"Silo-Signaling-Ticket": {"TICKET"}}) {
		t.Errorf("the core got request %q header %v", f.credID, f.credentials)
	}
	if err := c.SetTicket("r1", "", 0); errCode(err) != "invalid_argument" {
		t.Errorf("an empty ticket gave %v, want invalid_argument", err)
	}
	checkSigns("after a ticket", "TICKET")
	f.credErr = device.ErrStale
	if err := c.SetTicket("r0", "T", 0); errCode(err) != "stale" {
		t.Errorf("a superseded request gave %v, want stale", err)
	}
	checkSigns("after a refused ticket", "TICKET")
	f.credErr = nil
	if err := c.SetTicket("r2", "NEXT", time.Now().Add(time.Hour).UnixMilli()); err != nil {
		t.Fatal(err)
	}
	checkSigns("after a newer ticket", "NEXT")
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	checkSigns("after Close", "")
	given := len(f.credentials)
	if err := c.SetTicket("r3", "LATE", time.Now().Add(time.Hour).UnixMilli()); errCode(err) != "closed" || len(f.credentials) != given {
		t.Errorf("a ticket after Close gave %v and %d core calls, want closed and %d", err, len(f.credentials), given)
	}
	checkSigns("after a ticket that came too late", "")
}

func TestEnrollFailedMapsEveryCode(t *testing.T) {
	cases := []struct {
		code        string
		wantRotated bool
		wantRefuse  string
		wantDefer   bool
	}{
		{"direct_node_key_conflict", true, "", false},
		{"direct_device_limit", false, "device_limit", false},
		{"capability_disabled", false, "capability_unavailable", false},
		{"permission_denied", false, "capability_unavailable", false},
		{"session_expired", false, "session_expired", false},
		{"rate_limited", false, "", true},
		{"unavailable", false, "", true},
		{"", false, "", true},
	}
	for _, tc := range cases {
		c, f := newTestClient(t)
		if err := c.EnrollFailed("r1", tc.code); err != nil {
			t.Errorf("%q: %v", tc.code, err)
		}
		if tc.wantRotated != (len(f.rotated) == 1) {
			t.Errorf("%q: rotated %v, want %v", tc.code, f.rotated, tc.wantRotated)
		}
		if tc.wantRefuse == "" && len(f.refused) != 0 || tc.wantRefuse != "" && !reflect.DeepEqual(f.refused, [][2]string{{"r1", tc.wantRefuse}}) {
			t.Errorf("%q: refused %v, want reason %q", tc.code, f.refused, tc.wantRefuse)
		}
		if tc.wantDefer != reflect.DeepEqual(f.deferred, []string{"r1"}) || (!tc.wantDefer && len(f.deferred) != 0) {
			t.Errorf("%q: deferred %v, want %v", tc.code, f.deferred, tc.wantDefer)
		}
	}
	// A request that was superseded is stale, for a code the facade defers on as for any other.
	c, f := newTestClient(t)
	f.deferErr = device.ErrStale
	if err := c.EnrollFailed("r9", "rate_limited"); errCode(err) != "stale" {
		t.Errorf("a superseded request gave %v, want stale", err)
	}
}

func TestNoteIntentAndConnectionPath(t *testing.T) {
	c, f := newTestClient(t)
	c.NoteIntent("detail")
	c.NoteIntent("play")
	c.NoteIntent("browse")
	if !reflect.DeepEqual(f.intents, []device.Intent{device.IntentLikely, device.IntentCommitted}) {
		t.Errorf("intents = %v, want likely then committed", f.intents)
	}
	c.SetConnectionPath("direct_only")
	c.SetConnectionPath("sometimes")
	c.SetConnectionPath("automatic")
	if !reflect.DeepEqual(f.strict, []bool{true, false}) || c.connectionPath() != "automatic" {
		t.Errorf("strict calls = %v path %q, want [true false] and automatic", f.strict, c.connectionPath())
	}
}

func TestOpenProbeAsksForOneExactOneShotRoute(t *testing.T) {
	c, f := newTestClient(t)
	f.routeURLs = []string{"http://127.0.0.1:41234/d/0123456789abcdef0123456789abcdef/api/v2/playback/bandwidth-probe?size=5000000&media_transport=direct"}
	out, err := c.OpenProbe(1, 5_000_000, testAuth)
	if err != nil {
		t.Fatal(err)
	}
	check(t, "ProbeRoute", []byte(out))
	r := f.routes[0]
	want := device.Resource{Path: "/api/v2/playback/bandwidth-probe", RawQuery: "size=5000000&media_transport=direct", Query: device.QueryExact, OneShot: true}
	if !r.Wait || r.Regular || len(r.Resources) != 1 || !reflect.DeepEqual(r.Resources[0], want) || r.NeedKbps != 0 {
		t.Errorf("the probe route is %+v, want a waiting route of %+v", r, want)
	}
	if _, err := c.OpenProbe(2, 0, testAuth); errCode(err) != "invalid_argument" {
		t.Errorf("size 0 gave %v, want invalid_argument", err)
	}
	f.routeErr = device.ErrNotReady
	if _, err := c.OpenProbe(3, 1, testAuth); errCode(err) != "not_ready" {
		t.Errorf("no ready path gave %v, want not_ready", err)
	}
	if f.routes[1].ID == f.routes[0].ID {
		t.Error("two probes must not share a route ID")
	}
}

func TestRegularPlanTakesHTTP11AdviceOnlyOnAnAutomaticDevice(t *testing.T) {
	plan := `{"plan_id":"plan:a","session_id":"s","media_transport":"regular"}`
	c, f := newTestClient(t)
	f.advice = device.Advice{RequireHTTP11: true}
	out, err := c.StagePlan(callID(), plan, testAuth)
	if err != nil {
		t.Fatal(err)
	}
	check(t, "PlanRoute", []byte(out))
	var got planRoute
	if err := json.Unmarshal([]byte(out), &got); err != nil || got.Executor != "app" || !got.RequireHTTP11 || string(got.Plan) != plan || got.MediaTransport != "regular" || got.PlanID != "plan:a" {
		t.Errorf("an automatic device got %+v (%v)", got, err)
	}
	c.SetConnectionPath("direct_only")
	out, err = c.StagePlan(callID(), `{"plan_id":"plan:b","session_id":"s2","media_transport":"regular"}`, testAuth)
	if err != nil || strings.Contains(out, `"require_http11":true`) {
		t.Errorf("a direct_only device must not read advice for a regular plan: %v %s", err, out)
	}
}

func TestErrorsCrossAsCodesWithNoQuery(t *testing.T) {
	secret := &url.Error{Op: "Get", URL: "https://example.com/x?st=SECRET", Err: errors.New("refused")}
	cases := []struct {
		err  error
		want string
	}{
		{device.ErrStale, "stale"},
		{device.ErrClosed, "closed"},
		{device.ErrNotReady, "not_ready"},
		{device.ErrNotRunnable, "plan_not_runnable"},
		{errors.Join(device.ErrNotRunnable, errors.New("x")), "plan_not_runnable"},
		{secret, "internal"},
		{errors.New("a failure that names https://x.example/?st=SECRET"), "internal"},
		{nil, ""},
	}
	for _, tc := range cases {
		got := errCode(coded(tc.err))
		if got != tc.want {
			t.Errorf("coded(%v) = %q, want %q", tc.err, got, tc.want)
		}
	}
	if e := errCode(coded(errors.Join(device.ErrInvalid, errors.New("x")))); e != "invalid_argument" {
		t.Errorf("an invalid error crossed as %q", e)
	}
	got := coded(&invalidText{"invalid_argument: bad url https://x.example/p?st=SECRET"})
	if strings.Contains(got.Error(), "SECRET") || errCode(got) != "invalid_argument" || errDetail(got) != "bad url https://x.example/p?<query>" {
		t.Errorf("the detail must keep its words and lose its query: %q", got)
	}
}

// errCode returns the code of a facade error, "" for nil, and a marker when the text is not error JSON.
func errCode(err error) string {
	if err == nil {
		return ""
	}
	var e struct {
		Code string `json:"code"`
	}
	if json.Unmarshal([]byte(err.Error()), &e) != nil {
		return "not JSON: " + err.Error()
	}
	return e.Code
}

// errDetail returns the detail of a facade error, "" when it has none.
func errDetail(err error) string {
	var e struct {
		Detail string `json:"detail"`
	}
	_ = json.Unmarshal([]byte(err.Error()), &e)
	return e.Detail
}

// invalidText is an error that wraps device.ErrInvalid with a detail that names a URL.
type invalidText struct{ s string }

func (w *invalidText) Error() string        { return w.s }
func (w *invalidText) Is(target error) bool { return target == device.ErrInvalid }

func TestWaitChange(t *testing.T) {
	c, f := newTestClient(t)
	f.status.Generation = 4
	if gen, err := c.WaitChange(5000); err != nil || gen != 4 {
		t.Errorf("a newer status gave (%d, %v), want (4, nil) at once", gen, err)
	}
	start := time.Now()
	if gen, err := c.WaitChange(50); err != nil || gen != 4 || time.Since(start) < 40*time.Millisecond {
		t.Errorf("an unchanged status gave (%d, %v) after %v, want (4, nil) after the timeout", gen, err, time.Since(start))
	}
	if gen, err := c.WaitChange(0); err != nil || gen != 4 {
		t.Errorf("a zero timeout gave (%d, %v), want (4, nil)", gen, err)
	}
	f.status.Generation = 5
	c.Status()
	start = time.Now()
	if gen, err := c.WaitChange(50); err != nil || gen != 5 || time.Since(start) < 40*time.Millisecond {
		t.Errorf("after Status read generation 5 the wait must wait for a newer one: got (%d, %v) after %v", gen, err, time.Since(start))
	}
	f.waitErr = device.ErrClosed
	if _, err := c.WaitChange(10); errCode(err) != "closed" {
		t.Errorf("a closed core gave %v, want closed", err)
	}
}

func TestNewChecksItsConfig(t *testing.T) {
	bad := []*Config{nil, {BaseURL: "", DeviceID: "d"}, {BaseURL: "ftp://example.com", DeviceID: "d"}, {BaseURL: "https://u:p@example.com", DeviceID: "d"},
		{BaseURL: "https://example.com?x=1", DeviceID: "d"}, {BaseURL: "https://example.com", DeviceID: ""}, {BaseURL: "https://example.com", DeviceID: strings.Repeat("d", 129)}, {BaseURL: "https://example.com", DeviceID: "device\n1"},
		{BaseURL: "https://example.com", DeviceID: "d", NodeKey: []byte{1}}}
	for i, cfg := range bad {
		if c, err := New(cfg); errCode(err) != "invalid_argument" {
			t.Errorf("config %d: got (%v, %v), want invalid_argument", i, c, err)
		}
	}
	c, err := New(&Config{BaseURL: "https://example.com/silo/", DeviceID: "device-1"})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if len(c.NodeKey()) != 32 {
		t.Errorf("a client with no key must make one of 32 bytes, got %d", len(c.NodeKey()))
	}
	check(t, "Status", []byte(c.Status()))
}

var enrollKey = regexp.MustCompile(`^nodekey:[0-9a-f]{64}$`)

// The real core raises the enroll action; this pins the facade's end to end: the
// node key in the action is the public half of the key the client holds, and the
// action carries the connection path.
func TestRealCoreRaisesAnEnrollActionBoundToTheClientKey(t *testing.T) {
	key := bytes.Repeat([]byte{7}, 32)
	c, err := New(&Config{BaseURL: "https://example.com", DeviceID: "device-1", NodeKey: key})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if err := c.SetCapability(capabilityDoc(t, nil)); err != nil {
		t.Fatal(err)
	}
	c.SetConnectionPath("direct_only")
	c.NoteIntent("play")
	deadline := time.Now().Add(5 * time.Second)
	var act map[string]any
	for act == nil && time.Now().Before(deadline) {
		var st struct {
			Actions []map[string]any `json:"actions"`
		}
		out := c.Status()
		check(t, "Status", []byte(out))
		if err := json.Unmarshal([]byte(out), &st); err != nil {
			t.Fatal(err)
		}
		for _, a := range st.Actions {
			if a["type"] == "enroll" {
				act = a
			}
		}
		if act == nil {
			_, _ = c.WaitChange(100)
		}
	}
	if act == nil {
		t.Fatalf("no enroll action within 5 s: %s", c.Status())
	}
	nk, _ := act["node_key"].(string)
	if !enrollKey.MatchString(nk) {
		t.Errorf("node_key %q is not nodekey:<64 hex>", nk)
	}
	var priv [32]byte
	copy(priv[:], key)
	if want := engine.NodePrivateFromBytes(priv).Public().String(); nk != want {
		t.Errorf("node_key is %q, want the public half of the client's key %q", nk, want)
	}
	if act["connection_path"] != "direct_only" {
		t.Errorf("the enroll action is %v, want connection_path direct_only", act)
	}
}

func TestPlatformStateMatchesTheSchema(t *testing.T) {
	b, err := json.Marshal(device.Platform{LowPower: true, Foreground: true, RouteEpoch: 3,
		Interfaces: []device.Interface{{Name: "wlan0", Index: 2, MTU: 1500, Up: true, Addrs: []string{"10.0.0.2/24"}}}, DefaultRouteInterface: "wlan0"})
	if err != nil {
		t.Fatal(err)
	}
	check(t, "PlatformState", b)
}

func TestErrorJSON(t *testing.T) {
	cases := []struct {
		err  *codeError
		want string
	}{
		{errStale, `{"code":"stale"}`},
		{&codeError{code: "invalid_argument", detail: "a <b> & \"c\""}, `{"code":"invalid_argument","detail":"a <b> & \"c\""}`},
	}
	for _, tc := range cases {
		if got := tc.err.Error(); got != tc.want {
			t.Errorf("error text %q, want %q", got, tc.want)
		}
		check(t, "Error", []byte(tc.err.Error()))
	}
	if got := coded(errors.New("a failure that names https://x.example/?st=SECRET")).Error(); got != `{"code":"internal"}` {
		t.Errorf("an unknown error crossed as %q, want internal with no detail", got)
	}
}

func TestCancelledCode(t *testing.T) {
	for _, err := range []error{context.Canceled, fmt.Errorf("wait: %w", context.Canceled)} {
		if got := coded(err).Error(); got != `{"code":"cancelled"}` {
			t.Errorf("coded(%v) = %q, want cancelled", err, got)
		}
	}
}

// schemaDefs returns the $defs of contract/v2.schema.json as decoded JSON.
func schemaDefs(t *testing.T) map[string]any {
	t.Helper()
	raw, err := os.ReadFile("../contract/v2.schema.json")
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Defs map[string]any `json:"$defs"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	return doc.Defs
}

// knownValues returns the enum branch of the open set at path below $defs: the first
// anyOf branch of the node there, which may be a $ref to a definition. A path step
// into an array is its index.
func knownValues(t *testing.T, path ...string) []string {
	t.Helper()
	defs := schemaDefs(t)
	var cur any = defs
	for _, step := range path {
		switch n := cur.(type) {
		case map[string]any:
			cur = n[step]
		case []any:
			i, err := strconv.Atoi(step)
			if err != nil || i < 0 || i >= len(n) {
				t.Fatalf("schema path %v: %q is not an index of the array", path, step)
			}
			cur = n[i]
		default:
			t.Fatalf("schema path %v: nothing at %q", path, step)
		}
	}
	node, _ := cur.(map[string]any)
	if ref, ok := node["$ref"].(string); ok {
		node, _ = defs[strings.TrimPrefix(ref, "#/$defs/")].(map[string]any)
	}
	branches, _ := node["anyOf"].([]any)
	if len(branches) != 2 {
		t.Fatalf("schema path %v is not an open set: anyOf %v", path, node["anyOf"])
	}
	first, _ := branches[0].(map[string]any)
	enum, _ := first["enum"].([]any)
	if rest, _ := branches[1].(map[string]any); rest["type"] != "string" || len(enum) == 0 {
		t.Fatalf("schema path %v is not an enum branch then a string branch: %v", path, branches)
	}
	out := make([]string, len(enum))
	for i, v := range enum {
		out[i], _ = v.(string)
	}
	return out
}

// TestEmittedValuesAreTheSchemasKnownValues pins each open set's known branch to what
// the producer emits: the schema accepts any string, so only this test notices a
// producer value that the schema does not list, or one the producer no longer emits.
func TestEmittedValuesAreTheSchemasKnownValues(t *testing.T) {
	cases := []struct {
		name string
		path []string
		want []string
	}{
		{"engine", []string{"Status", "properties", "engine"}, []string{"off", "starting", "active"}},
		{"path", []string{"Status", "properties", "path"}, []string{"local", "direct", "regular"}},
		{"advice_reason", []string{"Status", "properties", "advice_reason"}, []string{"", "local_route", "not_enrolled", "capability_unavailable", "device_limit", "session_expired", "udp_blocked", "udp_slow", "direct_unavailable", "path_unconfirmed", "path_not_found"}},
		{"transport advice reason", []string{"TransportAdvice", "properties", "reason"}, []string{"", "local_route", "not_enrolled", "capability_unavailable", "device_limit", "session_expired", "udp_blocked", "udp_slow", "direct_unavailable", "path_unconfirmed", "path_not_found"}},
		{"facts", []string{"Status", "properties", "facts", "items"}, []string{"udp_blocked", "udp_slow", "direct_unavailable", "local_network_denied", "engine_failed", "coordination_failed"}},
		{"action type", []string{"ActionHead", "properties", "type"}, []string{"enroll", "refresh_capability", "replan", "stop_direct_only", "reopen_plans"}},
		{"refresh operation", []string{"RefreshCapabilityAction", "allOf", "1", "properties", "operation"}, []string{"register", "netmap", "signal"}},
		{"stop reason", []string{"StopDirectOnlyAction", "allOf", "1", "properties", "reason"}, []string{"path_lost", "direct_unavailable", "no_path", "udp_slow"}},
		{"enroll reason", []string{"EnrollAction", "allOf", "1", "properties", "reason"}, []string{"missing", "renew", "invalid_token", "connection_path_changed", "key_rotated"}},
		{"replan reason", []string{"ReplanAction", "allOf", "1", "properties", "reason"}, []string{"path_lost", "direct_unavailable", "no_path", "udp_slow"}},
	}
	for _, tc := range cases {
		got := knownValues(t, tc.path...)
		if !slices.Equal(got, tc.want) {
			t.Errorf("%s: the schema's known values are %q, the producer emits %q", tc.name, got, tc.want)
		}
	}
}

func TestSchemaAcceptsValuesALaterBundleAdds(t *testing.T) {
	later := `{"generation":9,"engine":"hibernating","path":"mesh","advice":"regular","advice_reason":"quota_exhausted","facts":["udp_blocked","cgnat"],
	"low_power":false,"actions":[{"id":"a1","type":"rotate_everything","generation":9,"anything":1},
	{"id":"a2","type":"enroll","generation":9,"enroll_id":"r","reason":"tenant_moved","node_key":"` + nodeKeyText + `","connection_path":"direct_only"},
	{"id":"a3","type":"replan","generation":9,"plan_id":"p","media_transport":"regular","require_http11":false,"reason":"cgnat"}]}`
	check(t, "Status", []byte(later))
	for _, bad := range []string{
		`{"generation":9,"engine":"off","path":"regular","advice":"relay","advice_reason":"","facts":[],"low_power":false,"actions":[]}`,
		`{"generation":9,"engine":"off","path":"regular","advice":"regular","advice_reason":"","facts":[],"low_power":false,"actions":[{"type":"enroll","generation":9}]}`,
	} {
		if err := schemaAccepts(t, "Status", bad); err == nil {
			t.Errorf("the schema accepted a status with a closed value or a head with no id: %s", bad)
		}
	}
}

func TestActionPayloads(t *testing.T) {
	out := encodeStatus(device.Status{Engine: "off", Path: "regular", Advice: "regular", Actions: allActions()}, "automatic")
	check(t, "Status", out)
	var got struct {
		Actions []map[string]any `json:"actions"`
	}
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatal(err)
	}
	byType := map[string]map[string]any{}
	for _, a := range got.Actions {
		byType[a["type"].(string)] = a
	}
	if a := byType["stop_direct_only"]; a["plan_id"] != "plan:p2" || a["reason"] != "no_path" {
		t.Errorf("the stop action is %v, want plan:p2 with the reason no_path", a)
	}
	if a := byType["refresh_capability"]; a["operation"] != "register" || a["status"] != float64(409) {
		t.Errorf("the refresh action is %v, want operation register and status 409", a)
	}
	if a := byType["replan"]; a["media_transport"] != "regular" || a["reason"] != "path_lost" {
		t.Errorf("the replan action is %v, want regular with the reason path_lost", a)
	}
}

func TestBackgroundActive(t *testing.T) {
	c, f := newTestClient(t)
	c.SetBackgroundActive(true)
	c.SetBackgroundActive(false)
	if !reflect.DeepEqual(f.background, []bool{true, false}) {
		t.Errorf("the core got background claims %v, want [true false]", f.background)
	}
}

func TestMediaTransportAnswersAdviceAndStop(t *testing.T) {
	cases := []struct {
		name   string
		advice device.Advice
		want   string
	}{
		{"direct", device.Advice{Direct: true}, `{"media_transport":"direct","stop":false}`},
		{"regular with a reason", device.Advice{Reason: "udp_slow"}, `{"media_transport":"regular","reason":"udp_slow","stop":false}`},
		{"the core's name is renamed", device.Advice{Reason: "no_credential"}, `{"media_transport":"regular","reason":"not_enrolled","stop":false}`},
		{"a strict device with no path", device.Advice{Reason: "path_unconfirmed", Stop: true}, `{"media_transport":"regular","reason":"path_unconfirmed","stop":true}`},
	}
	for i, tc := range cases {
		c, f := newTestClient(t)
		f.advice = tc.advice
		got, err := c.MediaTransport(int64(i + 1))
		if err != nil || got != tc.want {
			t.Errorf("%s: got (%q, %v), want %q", tc.name, got, err, tc.want)
		}
		check(t, "TransportAdvice", []byte(got))
	}
	c, _ := newTestClient(t)
	if _, err := c.MediaTransport(0); errCode(err) != "invalid_argument" {
		t.Errorf("call ID 0 gave %v, want invalid_argument", err)
	}
}

func TestMediaTransportCancel(t *testing.T) {
	// A cancel that comes first is remembered, so the call returns cancelled without asking the core.
	c, f := newTestClient(t)
	asked := false
	f.adviseFn = func(context.Context) device.Advice { asked = true; return device.Advice{} }
	c.Cancel(7)
	if _, err := c.MediaTransport(7); errCode(err) != "cancelled" || asked {
		t.Errorf("a call after its Cancel gave %v (core asked: %v), want cancelled without asking", err, asked)
	}
	if _, err := c.MediaTransport(7); err != nil || !asked {
		t.Errorf("a second call with the same ID gave %v: the tombstone is spent by the call it cancelled", err)
	}

	// A cancel during the wait ends it.
	started := make(chan struct{})
	f.adviseFn = func(ctx context.Context) device.Advice {
		close(started)
		<-ctx.Done()
		return device.Advice{Reason: "path_unconfirmed", Stop: true}
	}
	done := make(chan error, 1)
	go func() {
		_, err := c.MediaTransport(8)
		done <- err
	}()
	<-started
	c.Cancel(8)
	if err := <-done; errCode(err) != "cancelled" {
		t.Errorf("a cancel during the wait gave %v, want cancelled", err)
	}

	// Another call's ID is not touched, and a call ID in use is refused.
	hold := make(chan struct{})
	entered := make(chan struct{})
	f.adviseFn = func(ctx context.Context) device.Advice {
		close(entered)
		<-hold
		return device.Advice{Direct: true}
	}
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		if got, err := c.MediaTransport(9); err != nil || !strings.Contains(got, `"direct"`) {
			t.Errorf("call 9 gave (%q, %v) after a cancel for call 10, want direct", got, err)
		}
	}()
	<-entered
	c.Cancel(10)
	if _, err := c.MediaTransport(9); errCode(err) != "invalid_argument" {
		t.Errorf("a second call with a running ID gave %v, want invalid_argument", err)
	}
	close(hold)
	wg.Wait()
}

func TestACancelNoCallMeetsIsForgotten(t *testing.T) {
	c, _ := newTestClient(t)
	now := time.Unix(1_700_000_000, 0)
	c.calls.now = func() time.Time { return now }
	c.Cancel(5)
	now = now.Add(tombstoneLife)
	if _, err := c.MediaTransport(5); err != nil {
		t.Errorf("a call that starts after the tombstone's life gave %v, want it to run", err)
	}
	c.Cancel(6)
	now = now.Add(tombstoneLife - time.Second)
	if _, err := c.MediaTransport(6); errCode(err) != "cancelled" {
		t.Errorf("a call inside the tombstone's life gave %v, want cancelled", err)
	}
}

func TestMediaTransportAfterCloseIsClosed(t *testing.T) {
	c, f := newTestClient(t)
	f.advice = device.Advice{Direct: true}
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := c.MediaTransport(1); errCode(err) != "closed" {
		t.Errorf("MediaTransport after Close gave %v, want closed", err)
	}
	if _, err := c.OpenProbe(2, 1000, testAuth); errCode(err) != "closed" {
		t.Errorf("OpenProbe after Close gave %v, want closed", err)
	}
}

func TestMediaTransportThatCloseEndsIsClosed(t *testing.T) {
	c, f := newTestClient(t)
	closing := make(chan struct{})
	f.closeFn = func() { close(closing) }
	started := make(chan struct{})
	f.adviseFn = func(ctx context.Context) device.Advice {
		close(started)
		select {
		case <-ctx.Done():
		case <-closing: // the real core ends a wait when it closes
		}
		return device.Advice{Reason: "closed"}
	}
	done := make(chan error, 1)
	go func() {
		_, err := c.MediaTransport(1)
		done <- err
	}()
	<-started
	_ = c.Close()
	if err := <-done; errCode(err) != "closed" {
		t.Errorf("a wait that Close ended gave %v, want closed", err)
	}
}

func TestOpenProbeWaitCanBeCancelled(t *testing.T) {
	c, f := newTestClient(t)
	f.stageFn = func(ctx context.Context) error { <-ctx.Done(); return ctx.Err() }
	c.Cancel(4)
	if _, err := c.OpenProbe(4, 1000, testAuth); errCode(err) != "cancelled" || len(f.routes) != 0 {
		t.Errorf("a probe after its Cancel gave %v with %d routes staged, want cancelled and none", err, len(f.routes))
	}
	done := make(chan error, 1)
	go func() {
		_, err := c.OpenProbe(5, 1000, testAuth)
		done <- err
	}()
	for {
		f.mu.Lock()
		n := len(f.routes)
		f.mu.Unlock()
		if n == 1 {
			break
		}
		time.Sleep(time.Millisecond)
	}
	c.Cancel(5)
	if err := <-done; errCode(err) != "cancelled" {
		t.Errorf("a cancel during the probe's wait gave %v, want cancelled", err)
	}
}

var testCalls atomic.Int64

// callID returns a call ID that no other call in the test binary used.
func callID() int64 { return testCalls.Add(1) }

const planSession = "11111111-1111-4111-8111-111111111111"

func directPlan(id string) string {
	return `{"plan_id":"` + id + `","session_id":"` + planSession + `","media_transport":"direct","stream":{"url":"/api/v2/stream/` + planSession + `"},"effective_recipe":{"bitrate_kbps":8000}}`
}

func regularPlan(id string) string {
	return `{"plan_id":"` + id + `","session_id":"` + planSession + `","media_transport":"regular","effective_recipe":{"bitrate_kbps":8000}}`
}

// withLoopbackURL makes the fake core answer the one loopback URL a Direct plan's stream needs.
func withLoopbackURL(f *fakeCore) {
	f.routeURLs = []string{"http://127.0.0.1:41234/d/0123456789abcdef0123456789abcdef/api/v2/stream/" + planSession}
}

// stagePlan stages plan and returns its route.
func stagePlan(t *testing.T, c *Client, plan string) planRoute {
	t.Helper()
	out, err := c.StagePlan(callID(), plan, testAuth)
	if err != nil {
		t.Fatalf("StagePlan: %v", err)
	}
	check(t, "PlanRoute", []byte(out))
	var r planRoute
	if err := json.Unmarshal([]byte(out), &r); err != nil || r.Handle == "" {
		t.Fatalf("the route %s has no handle (%v)", out, err)
	}
	return r
}

// openPlan stages plan and activates it.
func openPlan(t *testing.T, c *Client, plan string) planRoute {
	t.Helper()
	r := stagePlan(t, c, plan)
	if err := c.ActivatePlan(r.Handle); err != nil {
		t.Fatalf("ActivatePlan: %v", err)
	}
	return r
}

// stagedCount returns how many staged plans the facade holds.
func stagedCount(c *Client) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.staged)
}

func routeRef(id string, serial uint64) device.RouteRef {
	return device.RouteRef{ID: id, Serial: serial}
}

// TestStageThenActivate walks the four cases of the stage-then-activate open: a Direct
// reopen of the same plan, a Regular replacement of it, a successor under a new plan
// ID, and a cancel before the stage is registered. Each cancel, whenever it comes,
// leaves the plan that is playing serving; only an activation replaces it.
func TestStageThenActivate(t *testing.T) {
	type successor struct {
		name    string
		plan    func(id string) string
		id      string
		serving func(f *fakeCore, a, b device.RouteRef) bool // whether the successor's open, once active, is the one serving
	}
	cases := []successor{
		{"a Direct reopen of the same plan", directPlan, "plan:a", func(f *fakeCore, _, b device.RouteRef) bool { return f.servingRef(b) }},
		{"a Regular replacement of the same plan", regularPlan, "plan:a", func(f *fakeCore, _, b device.RouteRef) bool { return !f.servingRef(b) }},
		{"a successor under a new plan ID", directPlan, "plan:b", func(f *fakeCore, _, b device.RouteRef) bool { return f.servingRef(b) }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, f := newTestClient(t)
			withLoopbackURL(f)
			a := openPlan(t, c, directPlan("plan:a"))
			aRef := f.staged[0].ref
			if !f.servingRef(aRef) {
				t.Fatal("the first plan does not serve after ActivatePlan")
			}
			stillPlaying := func(when string) {
				t.Helper()
				if !f.servingRef(aRef) || stagedCount(c) != 0 {
					t.Errorf("%s: the playing plan serves %v, the facade holds %d staged plans, want it serving and none staged", when, f.servingRef(aRef), stagedCount(c))
				}
			}

			// Cancel at stage start and during the readiness wait: the core's stage call blocks on the call's context.
			started := make(chan struct{})
			f.stageFn = func(ctx context.Context) error {
				close(started)
				<-ctx.Done()
				return ctx.Err()
			}
			id := callID()
			done := make(chan error, 1)
			go func() {
				_, err := c.StagePlan(id, tc.plan(tc.id), testAuth)
				done <- err
			}()
			<-started
			c.Cancel(id)
			if err := <-done; errCode(err) != "cancelled" {
				t.Errorf("a cancel during the stage gave %v, want cancelled", err)
			}
			stillPlaying("after a cancel during the stage")
			f.stageFn = nil

			// Cancel after the stage returned and before it is registered.
			id = callID()
			f.stageDone = func() { c.Cancel(id) }
			if _, err := c.StagePlan(id, tc.plan(tc.id), testAuth); errCode(err) != "cancelled" {
				t.Errorf("a cancel after the stage returned gave %v, want cancelled", err)
			}
			f.stageDone = nil
			if last := f.staged[len(f.staged)-1]; !last.discarded {
				t.Error("the stage that a cancel ended was not discarded")
			}
			stillPlaying("after a cancel before registration")

			// No cancel: the activation replaces the playing plan, and a cancel after it changes nothing.
			id = callID()
			out, err := c.StagePlan(id, tc.plan(tc.id), testAuth)
			if err != nil {
				t.Fatal(err)
			}
			var b planRoute
			if err := json.Unmarshal([]byte(out), &b); err != nil {
				t.Fatal(err)
			}
			if !f.servingRef(aRef) || stagedCount(c) != 1 {
				t.Errorf("after the stage that nothing cancelled the playing plan serves %v and the facade holds %d staged plans, want it serving and the one new stage", f.servingRef(aRef), stagedCount(c))
			}
			if err := c.ActivatePlan(b.Handle); err != nil {
				t.Fatal(err)
			}
			bRef := f.staged[len(f.staged)-1].ref
			c.Cancel(id)
			if !tc.serving(f, aRef, bRef) {
				t.Errorf("after the activation the successor serves %v, which its transport does not allow", f.servingRef(bRef))
			}
			if tc.id != "plan:a" && f.servingRef(aRef) {
				t.Error("the replaced plan of the session still serves after the activation")
			}
			if !slices.Contains(f.closed, aRef) {
				t.Errorf("closed = %v, want the replaced open %v closed by its ref", f.closed, aRef)
			}
			if a.Handle == b.Handle || stagedCount(c) != 0 {
				t.Errorf("handles %q and %q, %d staged: want two handles and none staged", a.Handle, b.Handle, stagedCount(c))
			}
		})
	}
}

func TestAFailedActivationAndCloseLeaveNoStagedPlan(t *testing.T) {
	c, f := newTestClient(t)
	withLoopbackURL(f)
	r := stagePlan(t, c, directPlan("plan:a"))
	f.staged[0].err = device.ErrNotReady
	if err := c.ActivatePlan(r.Handle); errCode(err) != "not_ready" {
		t.Errorf("an activation the core refused gave %v, want not_ready", err)
	}
	if stagedCount(c) != 0 || !f.staged[0].discarded {
		t.Errorf("after a failed activation the facade holds %d staged plans and the stage discarded is %v, want none and true", stagedCount(c), f.staged[0].discarded)
	}
	if err := c.ActivatePlan(r.Handle); errCode(err) != "not_ready" {
		t.Errorf("a second activation gave %v, want not_ready", err)
	}

	r = stagePlan(t, c, directPlan("plan:b"))
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	if stagedCount(c) != 0 || !f.staged[1].discarded {
		t.Errorf("after Close the facade holds %d staged plans and the stage discarded is %v, want none and true", stagedCount(c), f.staged[1].discarded)
	}
	if err := c.ActivatePlan(r.Handle); errCode(err) != "closed" {
		t.Errorf("an activation after Close gave %v, want closed", err)
	}
	if _, err := c.StagePlan(callID(), directPlan("plan:c"), testAuth); errCode(err) != "closed" {
		t.Errorf("a stage after Close gave %v, want closed", err)
	}
}

func TestDiscardPlanDropsAStage(t *testing.T) {
	c, f := newTestClient(t)
	withLoopbackURL(f)
	r := stagePlan(t, c, directPlan("plan:a"))
	c.DiscardPlan(r.Handle)
	c.DiscardPlan(r.Handle)
	if stagedCount(c) != 0 || !f.staged[0].discarded {
		t.Errorf("after DiscardPlan %d staged plans and discarded %v, want none and true", stagedCount(c), f.staged[0].discarded)
	}
	if err := c.ActivatePlan(r.Handle); errCode(err) != "not_ready" {
		t.Errorf("activating a discarded plan gave %v, want not_ready", err)
	}
}

func TestCloseHandleClosesThatOpenOnly(t *testing.T) {
	c, f := newTestClient(t)
	withLoopbackURL(f)
	a := openPlan(t, c, directPlan("plan:a"))
	b := openPlan(t, c, directPlan("plan:a"))
	aRef, bRef := f.staged[0].ref, f.staged[1].ref
	before := len(f.closed)
	c.ClosePlan(a.Handle) // the handle of an open that b replaced
	if len(f.closed) != before || !f.servingRef(bRef) {
		t.Errorf("a stale handle closed %v and the live open serves %v, want nothing closed and b serving", f.closed[before:], f.servingRef(bRef))
	}
	c.ClosePlan(b.Handle)
	if want := bRef; f.closed[len(f.closed)-1] != want || f.servingRef(bRef) || f.servingRef(aRef) {
		t.Errorf("closed = %v, b serves %v: want the live open closed by its ref", f.closed, f.servingRef(bRef))
	}
	c.ClosePlan(b.Handle)
	if len(f.closed) != before+1 {
		t.Errorf("a second close of the same handle closed again: %v", f.closed)
	}
	// A staged handle is the app's to activate or discard: ClosePlan leaves it, so a close that
	// races the activation cannot lose it.
	staged := stagePlan(t, c, directPlan("plan:c"))
	c.ClosePlan(staged.Handle)
	if stagedCount(c) != 1 || f.staged[2].discarded {
		t.Errorf("closing a staged handle left %d staged plans, discarded %v, want the stage kept", stagedCount(c), f.staged[2].discarded)
	}
	if err := c.ActivatePlan(staged.Handle); err != nil || !f.servingRef(f.staged[2].ref) {
		t.Errorf("activating the stage that ClosePlan left gave %v, serving %v, want it live", err, f.servingRef(f.staged[2].ref))
	}
}

func TestDismissActionPassesThePlanAndItsStaleness(t *testing.T) {
	c, f := newTestClient(t)
	if err := c.DismissAction("a1", ""); err != nil {
		t.Fatal(err)
	}
	if err := c.DismissAction("a2", "plan:x"); err != nil {
		t.Fatal(err)
	}
	if want := [][2]string{{"a1", ""}, {"a2", "plan:x"}}; !reflect.DeepEqual(f.dismissed, want) {
		t.Errorf("the core got %v, want %v", f.dismissed, want)
	}
	f.dismissErr = device.ErrStale
	if err := c.DismissAction("a3", ""); errCode(err) != "stale" {
		t.Errorf("an action that is gone gave %v, want stale", err)
	}
}

// offOriginPlan is a Direct plan whose stream is off the saved base origin, so it is not runnable.
func offOriginPlan(id string) string {
	return `{"plan_id":"` + id + `","session_id":"` + planSession + `","media_transport":"direct","stream":{"url":"https://cdn.example.net/api/v2/stream/x"}}`
}

// A successor that goes live between the core raising a failed open's action and the
// facade noting the failure has already passed the point where it would have answered it,
// so the facade closes the failed open at once.
func TestAFailedOpenIsAnsweredWhenItsSuccessorWentLiveFirst(t *testing.T) {
	c, f := newTestClient(t)
	withLoopbackURL(f)
	successor := stagePlan(t, c, regularPlan("plan:b"))
	f.failFn = func() {
		if err := c.ActivatePlan(successor.Handle); err != nil {
			t.Errorf("the successor's activation gave %v", err)
		}
	}
	if _, err := c.StagePlan(callID(), offOriginPlan("plan:a"), testAuth); errCode(err) != "plan_not_runnable" {
		t.Fatalf("a plan off the base origin gave %v, want plan_not_runnable", err)
	}
	if want := []device.RouteRef{routeRef("plan:a", 1001)}; !reflect.DeepEqual(f.closed, want) {
		t.Errorf("closed = %v, want the failed open %v closed at once", f.closed, want)
	}
	c.mu.Lock()
	waiting := len(c.failed[planSession])
	c.mu.Unlock()
	if waiting != 0 {
		t.Errorf("%d failed opens wait for a successor, want none", waiting)
	}
}

func TestAFailedOpenIsAnsweredByASuccessorOrADismissal(t *testing.T) {
	c, f := newTestClient(t)
	withLoopbackURL(f)
	bad := offOriginPlan("plan:a")
	if _, err := c.StagePlan(callID(), bad, testAuth); errCode(err) != "plan_not_runnable" {
		t.Fatalf("a plan off the base origin gave %v, want plan_not_runnable", err)
	}
	if len(f.failedOpens) != 1 || len(f.closed) != 0 {
		t.Fatalf("failed opens %v closed %v, want one failed open and nothing closed yet", f.failedOpens, f.closed)
	}
	// The routeless replan clears by its action's dismissal, and by the successor's activation.
	if err := c.DismissAction("a-replan", "plan:a"); err != nil {
		t.Fatal(err)
	}
	openPlan(t, c, regularPlan("plan:b"))
	if want := []device.RouteRef{routeRef("plan:a", 1001)}; !reflect.DeepEqual(f.closed, want) {
		t.Errorf("closed = %v, want the failed open %v closed by the successor's activation", f.closed, want)
	}
	// A second activation has nothing left to answer.
	openPlan(t, c, regularPlan("plan:c"))
	if len(f.closed) != 2 {
		t.Errorf("closed = %v, want only the failed open and the replaced plan:b", f.closed)
	}
}

// planWithStreamHeaders is a Direct plan with a stream and a sidecar subtitle, so its route has two
// resources, and the given stream.headers JSON object.
func planWithStreamHeaders(id, headers string) string {
	return `{"plan_id":"` + id + `","session_id":"` + planSession + `","media_transport":"direct","stream":{"url":"/api/v2/stream/` + planSession + `","headers":` + headers + `},` +
		`"subtitle":{"artifact":{"url":"/api/v2/stream/` + planSession + `/subtitles/1.vtt?file_id=42"}},"effective_recipe":{"bitrate_kbps":8000}}`
}

// withTwoLoopbackURLs answers the two loopback URLs of planWithStreamHeaders.
func withTwoLoopbackURLs(f *fakeCore) {
	loop := "http://127.0.0.1:41234/d/0123456789abcdef0123456789abcdef"
	f.routeURLs = []string{loop + "/api/v2/stream/" + planSession, loop + "/api/v2/stream/" + planSession + "/subtitles/1.vtt?file_id=42"}
}

var wantRouteHeaders = http.Header{"Authorization": {"Bearer BEARERTOKEN"}, "X-Silo-Device-Id": {testDevice}}

func TestStageAuthorization(t *testing.T) {
	c, f := newTestClient(t)
	withTwoLoopbackURLs(f)
	plan := planWithStreamHeaders("plan:a", `{"X-Plan":"PLANVALUE"}`)

	out, err := c.StagePlan(callID(), plan, testAuth)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out, "BEARERTOKEN") || strings.Contains(out, "PLANVALUE") {
		t.Errorf("the returned route holds a credential: %s", out)
	}
	var got struct {
		Plan struct {
			Stream struct {
				Headers map[string]any `json:"headers"`
			} `json:"stream"`
		} `json:"plan"`
	}
	if err := json.Unmarshal([]byte(out), &got); err != nil || got.Plan.Stream.Headers == nil || len(got.Plan.Stream.Headers) != 0 {
		t.Errorf("the returned plan's stream.headers is %v (%v), want {}", got.Plan.Stream.Headers, err)
	}
	r := f.routes[0]
	if !reflect.DeepEqual(r.Headers, wantRouteHeaders) {
		t.Errorf("route headers = %v, want the bearer and the device ID %v", r.Headers, wantRouteHeaders)
	}
	if want := (http.Header{"X-Plan": {"PLANVALUE"}}); len(r.Resources) != 2 || !reflect.DeepEqual(r.Resources[0].Headers, want) || r.Resources[1].Headers != nil {
		t.Errorf("resource headers = %v, want the plan's own on the stream resource only", r.Resources)
	}

	// The app's stream headers replace the plan's own; {} empties them; null keeps the plan's own.
	for _, tc := range []struct {
		auth string
		want http.Header
	}{
		{`{"bearer":"BEARERTOKEN","stream_headers":{"x-app":"APPVALUE"}}`, http.Header{"X-App": {"APPVALUE"}}},
		{`{"bearer":"BEARERTOKEN","stream_headers":{}}`, nil},
		{`{"bearer":"BEARERTOKEN","stream_headers":null}`, http.Header{"X-Plan": {"PLANVALUE"}}},
	} {
		n := len(f.routes)
		if _, err := c.StagePlan(callID(), plan, tc.auth); err != nil {
			t.Fatal(err)
		}
		if got := f.routes[n].Resources[0].Headers; !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s: stream resource headers = %v, want %v", tc.auth, got, tc.want)
		}
	}

	// A regular plan takes the authorization and sends nothing.
	n := len(f.routes)
	if _, err := c.StagePlan(callID(), regularPlan("plan:r"), testAuth); err != nil || f.routes[n].Headers != nil {
		t.Errorf("a regular plan gave %v and route headers %v, want none", err, f.routes[n].Headers)
	}
}

func TestProbeAuthorization(t *testing.T) {
	c, f := newTestClient(t)
	f.routeURLs = []string{"http://127.0.0.1:41234/d/0123456789abcdef0123456789abcdef/api/v2/playback/bandwidth-probe?size=1000&media_transport=direct"}
	out, err := c.OpenProbe(callID(), 1000, `{"bearer":"BEARERTOKEN","stream_headers":{"X-A":"STREAMVALUE"}}`)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out, "BEARERTOKEN") || strings.Contains(out, "STREAMVALUE") {
		t.Errorf("the probe route holds a credential: %s", out)
	}
	if len(f.routes) != 1 {
		t.Fatalf("%d routes staged, want exactly one", len(f.routes))
	}
	r := f.routes[0]
	if !reflect.DeepEqual(r.Headers, wantRouteHeaders) || len(r.Resources) != 1 || !r.Resources[0].OneShot || r.Resources[0].Headers != nil {
		t.Errorf("the probe route is %+v, want the bearer and device ID on the route, no stream header, one one-shot resource", r)
	}
	if len(f.staged) != 1 || !f.staged[0].activated {
		t.Errorf("staged %+v, want the probe's one stage activated", f.staged)
	}
}

// A Cancel that comes while the probe's stage is made ends the probe before its URL serves.
func TestAProbeCancelledAfterItsStageIsNeverActivated(t *testing.T) {
	c, f := newTestClient(t)
	f.routeURLs = []string{"http://127.0.0.1:41234/d/0123456789abcdef0123456789abcdef/api/v2/playback/bandwidth-probe?size=1000&media_transport=direct"}
	id := callID()
	f.stageDone = func() { c.Cancel(id) }
	if _, err := c.OpenProbe(id, 1000, testAuth); errCode(err) != "cancelled" {
		t.Errorf("a cancel after the probe's stage returned gave %v, want cancelled", err)
	}
	if len(f.staged) != 1 || f.staged[0].activated || !f.staged[0].discarded {
		t.Errorf("staged %+v, want the probe's one stage discarded and never activated", f.staged)
	}
}

func TestAuthorizationValidation(t *testing.T) {
	big := strings.Repeat("x", 8193)
	cases := map[string]string{
		"an empty bearer":                `{"bearer":""}`,
		"no bearer":                      `{}`,
		"a bearer with a space":          `{"bearer":"a b"}`,
		"a bearer above 0x7E":            `{"bearer":"café"}`,
		"an oversize bearer":             `{"bearer":"` + big + `"}`,
		"CR and LF in a stream value":    `{"bearer":"b","stream_headers":{"X-A":"v\r\nINJECTED"}}`,
		"a Host stream header":           `{"bearer":"b","stream_headers":{"Host":"INJECTED"}}`,
		"the device ID header":           `{"bearer":"b","stream_headers":{"x-silo-device-id":"INJECTED"}}`,
		"an oversize stream value":       `{"bearer":"b","stream_headers":{"X-A":"` + big + `"}}`,
		"a repeated stream name":         `{"bearer":"b","stream_headers":{"x-a":"1","X-A":"2"}}`,
		"stream headers that are a list": `{"bearer":"b","stream_headers":["INJECTED"]}`,
		"a null stream header value":     `{"bearer":"b","stream_headers":{"X-A":null}}`,
		"not JSON":                       `bearer INJECTED`,
	}
	for name, auth := range cases {
		c, f := newTestClient(t)
		withTwoLoopbackURLs(f)
		openPlan(t, c, planWithStreamHeaders("plan:live", `{}`))
		calls := map[string]func() error{
			"StagePlan":           func() error { _, err := c.StagePlan(callID(), planWithStreamHeaders("plan:a", `{}`), auth); return err },
			"OpenProbe":           func() error { _, err := c.OpenProbe(callID(), 1000, auth); return err },
			"UpdateAuthorization": func() error { return c.UpdateAuthorization("1:plan:live", auth) },
		}
		for call, run := range calls {
			err := run()
			if errCode(err) != "invalid_argument" {
				t.Errorf("%s with %s gave %v, want invalid_argument", call, name, err)
				continue
			}
			if d := errDetail(err); d == "" || strings.Contains(d, "INJECTED") || strings.Contains(d, "caf") || strings.Contains(d, "xxxx") {
				t.Errorf("%s with %s: the detail %q must name the field and hold no input value", call, name, d)
			}
		}
		if len(f.routes) != 1 || len(f.headerSets) != 0 {
			t.Errorf("%s: %d routes staged and %d header updates, want only the live plan's route", name, len(f.routes), len(f.headerSets))
		}
	}

	// A bearer of 8192 visible ASCII bytes is accepted.
	c, f := newTestClient(t)
	withTwoLoopbackURLs(f)
	if _, err := c.StagePlan(callID(), planWithStreamHeaders("plan:a", `{}`), `{"bearer":"`+strings.Repeat("x", 8192)+`"}`); err != nil {
		t.Errorf("a bearer of 8192 bytes gave %v, want it accepted", err)
	}
	// The plan's own stream headers go through the same rules, and the refusal is plan_not_runnable
	// whose detail names the field and holds no value.
	_, err := c.StagePlan(callID(), planWithStreamHeaders("plan:b", `{"X-A":"v\r\nPLANINJECTED"}`), testAuth)
	if errCode(err) != "plan_not_runnable" || strings.Contains(err.Error(), "PLANINJECTED") || !strings.Contains(errDetail(err), "stream.headers") {
		t.Errorf("a plan whose own stream.headers holds CR gave %v, want plan_not_runnable naming stream.headers and no value", err)
	}
	if len(f.failedOpens) != 1 {
		t.Errorf("failed opens %v, want the refused plan's open failed once", f.failedOpens)
	}
}

func TestUpdateAuthorization(t *testing.T) {
	c, f := newTestClient(t)
	withTwoLoopbackURLs(f)
	r := openPlan(t, c, planWithStreamHeaders("plan:a", `{"X-Plan":"PLANVALUE"}`))
	ref := f.staged[0].ref
	route := func(bearer string) http.Header {
		return http.Header{"Authorization": {"Bearer " + bearer}, "X-Silo-Device-Id": {testDevice}}
	}
	cases := []struct {
		name      string
		auth      string
		bearer    string
		resources []http.Header
	}{
		{"stream_headers absent keeps the stream set", `{"bearer":"NEW1"}`, "NEW1", nil},
		{"stream_headers null keeps the stream set", `{"bearer":"NEW2","stream_headers":null}`, "NEW2", nil},
		{"stream_headers {} empties it", `{"bearer":"NEW3","stream_headers":{}}`, "NEW3", []http.Header{{}, nil}},
		{"an object replaces it", `{"bearer":"NEW4","stream_headers":{"x-new":"V"}}`, "NEW4", []http.Header{{"X-New": {"V"}}, nil}},
	}
	for i, tc := range cases {
		if err := c.UpdateAuthorization(r.Handle, tc.auth); err != nil {
			t.Errorf("%s: %v", tc.name, err)
			continue
		}
		got := f.headerSets[i]
		if got.ref != ref || !reflect.DeepEqual(got.h, route(tc.bearer)) {
			t.Errorf("%s: the core got ref %v headers %v, want %v with the bearer and the device ID", tc.name, got.ref, got.h, ref)
		}
		if !reflect.DeepEqual(got.resources, tc.resources) || (tc.resources != nil && (got.resources[0] == nil)) {
			t.Errorf("%s: resources = %#v, want %#v", tc.name, got.resources, tc.resources)
		}
	}

	// A handle that is not live is stale, and so is one the core no longer has.
	n := len(f.headerSets)
	for _, h := range []string{"99:plan:nope", stagePlan(t, c, planWithStreamHeaders("plan:b", `{}`)).Handle} {
		if err := c.UpdateAuthorization(h, testAuth); errCode(err) != "stale" {
			t.Errorf("handle %q gave %v, want stale", h, err)
		}
	}
	if len(f.headerSets) != n {
		t.Errorf("a stale handle reached the core: %v", f.headerSets[n:])
	}
	f.headersErr = device.ErrStale
	if err := c.UpdateAuthorization(r.Handle, testAuth); errCode(err) != "stale" {
		t.Errorf("an open the core ended gave %v, want stale", err)
	}
	f.headersErr = nil
	c.ClosePlan(r.Handle)
	if err := c.UpdateAuthorization(r.Handle, testAuth); errCode(err) != "stale" {
		t.Errorf("a closed handle gave %v, want stale", err)
	}

	// A regular handle does nothing and never reaches the core.
	rc, rf := newTestClient(t)
	reg := openPlan(t, rc, regularPlan("plan:r"))
	if err := rc.UpdateAuthorization(reg.Handle, testAuth); err != nil || len(rf.headerSets) != 0 {
		t.Errorf("a regular handle gave %v and %d core calls, want nil and none", err, len(rf.headerSets))
	}
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	if err := c.UpdateAuthorization(r.Handle, testAuth); errCode(err) != "closed" {
		t.Errorf("an update after Close gave %v, want closed", err)
	}
}

func TestSchemaOfMediaAuthorization(t *testing.T) {
	for _, ok := range []string{testAuth, `{"bearer":"b","stream_headers":{}}`, `{"bearer":"b","stream_headers":null}`, `{"bearer":"b","stream_headers":{"X-A":"v"}}`} {
		if err := schemaAccepts(t, "MediaAuthorization", ok); err != nil {
			t.Errorf("%s: %v", ok, err)
		}
	}
	for _, bad := range []string{`{}`, `{"bearer":""}`, `{"bearer":"a b"}`, `{"bearer":"b","stream_headers":["x"]}`, `{"bearer":"b","stream_headers":{"X-A":1}}`} {
		if err := schemaAccepts(t, "MediaAuthorization", bad); err == nil {
			t.Errorf("%s: the schema accepts it, want a refusal", bad)
		}
	}
}
