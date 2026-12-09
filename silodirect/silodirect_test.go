package silodirect

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"os"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/darthShadow/shunpike/coordination/protocol"
	"github.com/darthShadow/shunpike/device"
	"github.com/darthShadow/shunpike/engine"
	"github.com/santhosh-tekuri/jsonschema/v6"
)

const nodeKeyText = "nodekey:0102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f20"

// fakeCore stands in for the device core: it records what the facade asks and
// answers what a test sets.
type fakeCore struct {
	hosts       []device.Host
	hostErr     error
	strict      []bool
	credentials []http.Header
	credID      string
	credErr     error
	refused     [][2]string
	rotated     []string
	intents     []device.Intent
	advice      device.Advice
	routes      []device.Route
	routeURLs   []string
	routeErr    error
	abandoned   [][2]string
	closed      []string
	readings    []device.Reading
	status      device.Status
	waitErr     error
}

func (f *fakeCore) SetHost(h device.Host) error { f.hosts = append(f.hosts, h); return f.hostErr }
func (f *fakeCore) SetStrict(s bool)            { f.strict = append(f.strict, s) }
func (f *fakeCore) SetLocalRoute(bool)          {}
func (f *fakeCore) SetCredential(id string, h http.Header, _ time.Time) error {
	f.credID = id
	f.credentials = append(f.credentials, h)
	return f.credErr
}
func (f *fakeCore) RefuseCredential(id, reason string) error {
	f.refused = append(f.refused, [2]string{id, reason})
	return nil
}
func (f *fakeCore) RotateKey(id string) error            { f.rotated = append(f.rotated, id); return nil }
func (f *fakeCore) NodeKey() []byte                      { return make([]byte, 32) }
func (f *fakeCore) NoteIntent(i device.Intent)           { f.intents = append(f.intents, i) }
func (f *fakeCore) Advise(context.Context) device.Advice { return f.advice }
func (f *fakeCore) OpenRoute(r device.Route) ([]string, error) {
	f.routes = append(f.routes, r)
	return f.routeURLs, f.routeErr
}
func (f *fakeCore) Abandon(id, reason string) {
	f.abandoned = append(f.abandoned, [2]string{id, reason})
}
func (f *fakeCore) CloseRoute(id string) { f.closed = append(f.closed, id) }
func (f *fakeCore) RecordReading(r device.Reading) error {
	f.readings = append(f.readings, r)
	return nil
}
func (f *fakeCore) Comparison() device.Comparison { return device.Comparison{} }
func (f *fakeCore) Status() device.Status         { return f.status }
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
func (f *fakeCore) Close() error { return nil }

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
	return newClient(f, testBase(t)), f
}

// check validates js against one definition of contract/v1.schema.json.
func check(t *testing.T, def string, js []byte) {
	t.Helper()
	raw, err := os.ReadFile("../contract/v1.schema.json")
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
	inst, err := jsonschema.UnmarshalJSON(bytes.NewReader(js))
	if err != nil {
		t.Fatalf("%s: not JSON: %v: %s", def, err, js)
	}
	if err := s.Validate(inst); err != nil {
		t.Errorf("%s does not match the schema: %v\n%s", def, err, js)
	}
}

func allActions() []device.Action {
	return []device.Action{
		{Kind: device.ActionCredential, ID: "a1", Generation: 3, RequestID: "r1", Reason: "policy_changed", NodeKey: nodeKeyText},
		{Kind: device.ActionRefused, ID: "a2", Generation: 3, Op: "register", Status: 409},
		{Kind: device.ActionFallback, ID: "a3", Generation: 4, RouteID: "plan:p1", Reason: "path_lost", RequireHTTP11: true},
		{Kind: device.ActionStop, ID: "a4", Generation: 4, RouteID: "plan:p2"},
		{Kind: device.ActionSample, ID: "a5", Generation: 5, RouteID: "plan:p3", SampleID: "s1", MaxBytes: 1 << 20, MaxMs: 3000, RequireHTTP11: true},
		{Kind: device.ActionReopen, ID: "a6", Generation: 5, RouteIDs: []string{"plan:p1", "plan:p4"}},
	}
}

func TestStatusEncodingMatchesTheSchema(t *testing.T) {
	c, f := newTestClient(t)
	f.status = device.Status{Generation: 5, Engine: "active", Path: "direct", Advice: "regular", AdviceReason: "no_credential", Facts: []string{"udp_slow"}, Actions: allActions()}
	c.SetConnectionPath("direct_only")
	out := c.Status()
	check(t, "Status", []byte(out))
	var got struct {
		AdviceReason string `json:"advice_reason"`
		Actions      []map[string]any
	}
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatal(err)
	}
	if got.AdviceReason != "not_enrolled" {
		t.Errorf("advice_reason is %q, want not_enrolled", got.AdviceReason)
	}
	wantTypes := []string{"enroll", "refresh_capability", "replan", "stop_direct_only", "regular_sample", "reopen_plans"}
	for i, a := range got.Actions {
		if a["type"] != wantTypes[i] {
			t.Errorf("action %d has type %v, want %s", i, a["type"], wantTypes[i])
		}
	}
	enroll := got.Actions[0]
	if enroll["enroll_id"] != "r1" || enroll["reason"] != "connection_path_changed" || enroll["connection_path"] != "direct_only" || enroll["node_key"] != nodeKeyText {
		t.Errorf("the enroll action is %v", enroll)
	}
	if got.Actions[2]["media_transport"] != "regular" || got.Actions[2]["plan_id"] != "plan:p1" || got.Actions[4]["plan_id"] != "plan:p3" {
		t.Errorf("the replan or sample action is wrong: %v %v", got.Actions[2], got.Actions[4])
	}
}

func TestAdviceAndCredentialReasonsAreRenamed(t *testing.T) {
	cases := map[string]string{
		"no_credential": "not_enrolled", "host_unavailable": "capability_unavailable",
		"device_limit": "device_limit", "local_route": "local_route", "low_power": "low_power",
		"udp_blocked": "udp_blocked", "udp_slow": "udp_slow", "direct_unavailable": "direct_unavailable",
		"path_unconfirmed": "path_unconfirmed", "": "",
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

func TestComparisonAndReadingRoundTripThroughTheSchema(t *testing.T) {
	c, f := newTestClient(t)
	in := `{"class":"direct","kbps":42000,"bytes":1048576,"ms":200,"started_unix_ms":1700000000000,"lanes":2,"source":"quick","protocol":"h3","lower_bound":false,"sample_id":""}`
	check(t, "Reading", []byte(in))
	if err := c.RecordReading(in); err != nil {
		t.Fatal(err)
	}
	want := device.Reading{Direct: true, Kbps: 42000, Bytes: 1048576, Ms: 200, StartedUnixMs: 1700000000000, Lanes: 2, Source: "quick", Protocol: "h3"}
	if len(f.readings) != 1 || f.readings[0] != want {
		t.Errorf("the core got %+v, want %+v", f.readings, want)
	}
	check(t, "Comparison", []byte(c.SpeedComparison()))
	out := encodeComparison(device.Comparison{Direct: &device.ComparedReading{Reading: want, AgeS: 7}, Reason: "one_side"})
	check(t, "Comparison", out)
	for _, bad := range []string{`{"class":"relay"}`, `[]`, `{`} {
		if err := c.RecordReading(bad); err == nil || !strings.HasPrefix(err.Error(), "invalid_argument") {
			t.Errorf("reading %q: error %v, want invalid_argument", bad, err)
		}
	}
}

func capabilityDoc(t *testing.T, edit func(d map[string]any)) string {
	t.Helper()
	d := map[string]any{
		"state": "available", "allowed": true, "protocol_revision": protocol.Revision,
		"coordination_url": "/api/v2/direct/coordination", "tls_pin": testPin, "stun_servers": []string{"stun.example.com:3478"},
		"quiet_idle": true, "ack_decimation": true, "receive_window_mib": 8,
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
		Quiet: true, StopOn: []int{409},
	}
	if len(f.hosts) != 1 || !reflect.DeepEqual(f.hosts[0], want) {
		t.Errorf("SetHost got %+v, want one %+v", f.hosts, want)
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
	c := newClient(f, &url.URL{Scheme: "http", Host: "example.com"})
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
		if err == nil || !strings.HasPrefix(err.Error(), "invalid_argument") {
			t.Errorf("%s: error %v, want invalid_argument", name, err)
		}
		if len(f.hosts) != 1 || !reflect.DeepEqual(f.hosts[0], device.Host{}) {
			t.Errorf("%s: SetHost got %+v, want the zero host", name, f.hosts)
		}
	}
	c, f := newTestClient(t)
	f.hostErr = errors.New("boom https://x.example/?st=SECRET")
	err := c.SetCapability(capabilityDoc(t, nil))
	if err == nil || err.Error() != "internal" {
		t.Errorf("a core failure gave %v, want internal with no detail", err)
	}
	if len(f.hosts) != 2 || !reflect.DeepEqual(f.hosts[1], device.Host{}) {
		t.Errorf("after the core failed the facade must clear the host: %+v", f.hosts)
	}
}

func TestSetTicketCarriesTheSigningHeaderAndNoMore(t *testing.T) {
	c, f := newTestClient(t)
	if err := c.SetTicket("r1", "TICKET", time.Now().Add(time.Hour).UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if f.credID != "r1" || len(f.credentials) != 1 || !reflect.DeepEqual(f.credentials[0], http.Header{"Silo-Signaling-Ticket": {"TICKET"}}) {
		t.Errorf("the core got request %q header %v", f.credID, f.credentials)
	}
	if err := c.SetTicket("r1", "", 0); err == nil || !strings.HasPrefix(err.Error(), "invalid_argument") {
		t.Errorf("an empty ticket gave %v, want invalid_argument", err)
	}
	f.credErr = device.ErrStale
	if err := c.SetTicket("r0", "T", 0); err == nil || err.Error() != "stale" {
		t.Errorf("a superseded request gave %v, want stale", err)
	}
}

func TestEnrollFailedMapsSiloProblemCodes(t *testing.T) {
	cases := []struct {
		code        string
		wantRotated bool
		wantRefuse  string
	}{
		{"direct_node_key_conflict", true, ""},
		{"direct_device_limit", false, "device_limit"},
		{"capability_disabled", false, "capability_unavailable"},
		{"permission_denied", false, "capability_unavailable"},
	}
	for _, tc := range cases {
		c, f := newTestClient(t)
		if err := c.EnrollFailed("r1", tc.code); err != nil {
			t.Errorf("%s: %v", tc.code, err)
		}
		if tc.wantRotated != (len(f.rotated) == 1) {
			t.Errorf("%s: rotated %v, want %v", tc.code, f.rotated, tc.wantRotated)
		}
		if tc.wantRefuse == "" && len(f.refused) != 0 || tc.wantRefuse != "" && !reflect.DeepEqual(f.refused, [][2]string{{"r1", tc.wantRefuse}}) {
			t.Errorf("%s: refused %v, want reason %q", tc.code, f.refused, tc.wantRefuse)
		}
	}
	// Another code leaves a pending enroll action alone and reports stale for none.
	c, f := newTestClient(t)
	f.status.Actions = []device.Action{{Kind: device.ActionCredential, ID: "a", RequestID: "r1"}}
	if err := c.EnrollFailed("r1", "rate_limited"); err != nil || len(f.rotated)+len(f.refused) != 0 {
		t.Errorf("an unknown code with a pending action gave %v and changed the core", err)
	}
	if err := c.EnrollFailed("r9", "rate_limited"); err == nil || err.Error() != "stale" {
		t.Errorf("an unknown code with no pending action gave %v, want stale", err)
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
	out, err := c.OpenProbe(5_000_000)
	if err != nil {
		t.Fatal(err)
	}
	check(t, "ProbeRoute", []byte(out))
	r := f.routes[0]
	want := device.Resource{Path: "/api/v2/playback/bandwidth-probe", RawQuery: "size=5000000&media_transport=direct", Query: device.QueryExact, OneShot: true}
	if !r.Wait || r.Regular || len(r.Resources) != 1 || !reflect.DeepEqual(r.Resources[0], want) || r.NeedKbps != 0 {
		t.Errorf("the probe route is %+v, want a waiting route of %+v", r, want)
	}
	if _, err := c.OpenProbe(0); err == nil || !strings.HasPrefix(err.Error(), "invalid_argument") {
		t.Errorf("size 0 gave %v, want invalid_argument", err)
	}
	f.routeErr = device.ErrNotReady
	if _, err := c.OpenProbe(1); err == nil || err.Error() != "not_ready" {
		t.Errorf("no ready path gave %v, want not_ready", err)
	}
	if f.routes[1].ID == f.routes[0].ID {
		t.Error("two probes must not share a route ID")
	}
}

func TestOpenPlanClosesThePredecessorOfTheSameSession(t *testing.T) {
	c, f := newTestClient(t)
	const s = "11111111-1111-4111-8111-111111111111"
	regular := func(id string) string {
		return `{"plan_id":"` + id + `","session_id":"` + s + `","media_transport":"regular","effective_recipe":{"bitrate_kbps":8000}}`
	}
	for _, id := range []string{"plan:a", "plan:b", "plan:b"} {
		if _, err := c.OpenPlan(regular(id)); err != nil {
			t.Fatal(err)
		}
	}
	if !reflect.DeepEqual(f.closed, []string{"plan:a"}) {
		t.Errorf("closed = %v, want only the first plan, once", f.closed)
	}
	c.ClosePlan("plan:b")
	if !reflect.DeepEqual(f.closed, []string{"plan:a", "plan:b"}) {
		t.Errorf("closed = %v, want plan:a then plan:b", f.closed)
	}
	if _, err := c.OpenPlan(regular("plan:c")); err != nil || len(f.closed) != 2 {
		t.Errorf("a plan after ClosePlan must not close anything: %v closed %v", err, f.closed)
	}
}

func TestRegularPlanTakesHTTP11AdviceOnlyOnAnAutomaticDevice(t *testing.T) {
	plan := `{"plan_id":"plan:a","session_id":"s","media_transport":"regular"}`
	c, f := newTestClient(t)
	f.advice = device.Advice{RequireHTTP11: true}
	out, err := c.OpenPlan(plan)
	if err != nil {
		t.Fatal(err)
	}
	check(t, "PlanRoute", []byte(out))
	var got planRoute
	if err := json.Unmarshal([]byte(out), &got); err != nil || got.Executor != "app" || !got.RequireHTTP11 || string(got.Plan) != plan {
		t.Errorf("an automatic device got %+v (%v)", got, err)
	}
	c.SetConnectionPath("direct_only")
	out, err = c.OpenPlan(`{"plan_id":"plan:b","session_id":"s2","media_transport":"regular"}`)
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
		got := ""
		if e := coded(tc.err); e != nil {
			got = e.Error()
		}
		if got != tc.want {
			t.Errorf("coded(%v) = %q, want %q", tc.err, got, tc.want)
		}
	}
	e := coded(errors.Join(device.ErrInvalid, errors.New("x"))).Error()
	if !strings.HasPrefix(e, "invalid_argument") {
		t.Errorf("an invalid error crossed as %q", e)
	}
	got := coded(&invalidText{"invalid_argument: bad url https://x.example/p?st=SECRET"}).Error()
	if strings.Contains(got, "SECRET") || !strings.HasPrefix(got, "invalid_argument: bad url ") {
		t.Errorf("the detail must keep its words and lose its query: %q", got)
	}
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
	if _, err := c.WaitChange(10); err == nil || err.Error() != "closed" {
		t.Errorf("a closed core gave %v, want closed", err)
	}
}

func TestNewChecksItsConfig(t *testing.T) {
	bad := []*Config{nil, {BaseURL: "", DeviceID: "d"}, {BaseURL: "ftp://example.com", DeviceID: "d"}, {BaseURL: "https://u:p@example.com", DeviceID: "d"},
		{BaseURL: "https://example.com?x=1", DeviceID: "d"}, {BaseURL: "https://example.com", DeviceID: ""}, {BaseURL: "https://example.com", DeviceID: strings.Repeat("d", 129)},
		{BaseURL: "https://example.com", DeviceID: "d", NodeKey: []byte{1}}}
	for i, cfg := range bad {
		if c, err := New(cfg); err == nil || !strings.HasPrefix(err.Error(), "invalid_argument") {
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
	// The state is process-wide: put it back so a repeated run starts as the first did.
	t.Cleanup(func() { SetPlatform(`{"low_power":false,"foreground":true,"background_media":false,"route_epoch":0}`) })
	SetPlatform(string(b))
	SetPlatform("{")
}
