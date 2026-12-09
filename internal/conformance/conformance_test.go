package conformance

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// The secrets no output may hold.
const (
	secretAuth   = "Bearer HEADERSECRET"
	secretPlan   = "PLANSECRET"
	secretQuery  = "SECRETQUERY"
	secretTicket = "TICKETSECRET"
	// secretGateway and secretPath are tokens in a URL path, which a query filter does not remove.
	secretGateway = "GATEWAYTOKEN"
	secretPath    = "PATHSECRET"
	session1      = "11111111-1111-4111-8111-111111111111"
)

// mock is an httptest stand-in for the Silo routes the driver calls.
type mock struct {
	srv *httptest.Server

	mu         sync.Mutex
	enrolls    int
	enrollBody []map[string]any
	starts     []map[string]any
	replans    []map[string]any
	onStart    func()
	// cap is the most media bytes a Range read gets before the mock holds the read; 0 holds none back.
	cap     int64
	release chan struct{}
	fail500 bool
	// noDevice lists the API requests that arrived without the device ID.
	noDevice []string
	// tlsConf trusts the server when it serves HTTPS with HTTP/2; nil for plain HTTP.
	tlsConf *tls.Config
}

func newMock(t *testing.T) *mock { t.Helper(); return newMockServer(t, false) }

// newMockTLS serves HTTPS with HTTP/2, as a real origin does.
func newMockTLS(t *testing.T) *mock { t.Helper(); return newMockServer(t, true) }

func newMockServer(t *testing.T, useTLS bool) *mock {
	t.Helper()
	m := &mock{release: make(chan struct{})}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v2/capabilities/direct-connections", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"state":"available","coordination_url":"/api/v2/direct/coord","tls_pin":"cGlu","hosts":[{"host_id":"api","state":"available","node_key":"nodekey:0102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f20"}]}`)
	})
	mux.HandleFunc("POST /api/v2/direct-connections/enrollment", func(w http.ResponseWriter, r *http.Request) {
		var b map[string]any
		_ = json.NewDecoder(r.Body).Decode(&b)
		m.mu.Lock()
		m.enrolls++
		m.enrollBody = append(m.enrollBody, b)
		m.mu.Unlock()
		if r.Header.Get("X-Silo-Device-Id") == "" {
			http.Error(w, "device header", http.StatusBadRequest)
			return
		}
		_, _ = io.WriteString(w, `{"ticket":"`+secretTicket+`","expires_at":"`+time.Now().Add(10*time.Minute).UTC().Format(time.RFC3339)+`","coordination_url":"/api/v2/direct/coord"}`)
	})
	mux.HandleFunc("GET /api/v2/playback/capabilities", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"installation_id":"inst-1"}`)
	})
	mux.HandleFunc("GET /api/v2/watch/item1", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"versions":[{"file_id":7}]}`)
	})
	decision := func(transport string) string {
		return `{"outcome":"playable","session_id":"` + session1 + `","playback_plan":{"plan_id":"plan:` + transport + `0001","plan_attempt_key":"v3:key12345","session_id":"` + session1 +
			`","media_transport":"` + transport + `","effective_recipe":{"bitrate_kbps":8000},"stream":{"url":"/api/v2/stream/` + session1 +
			`?st=` + secretQuery + `","headers":{"X-Plan-Header":"` + secretPlan + `"}}}}`
	}
	mux.HandleFunc("POST /api/v2/playback/start", func(w http.ResponseWriter, r *http.Request) {
		var b map[string]any
		_ = json.NewDecoder(r.Body).Decode(&b)
		m.mu.Lock()
		m.starts = append(m.starts, b)
		hook := m.onStart
		m.mu.Unlock()
		if hook != nil {
			hook()
		}
		w.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(w, decision(b["media_transport"].(string)))
	})
	mux.HandleFunc("POST /api/v2/playback/"+session1+"/replan", func(w http.ResponseWriter, r *http.Request) {
		var b map[string]any
		_ = json.NewDecoder(r.Body).Decode(&b)
		m.mu.Lock()
		m.replans = append(m.replans, b)
		m.mu.Unlock()
		_, _ = io.WriteString(w, decision(b["media_transport"].(string)))
	})
	mux.HandleFunc("GET /api/v2/stream/"+session1, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != secretAuth || r.Header.Get("X-Plan-Header") != secretPlan {
			http.Error(w, "headers", http.StatusUnauthorized)
			return
		}
		m.mu.Lock()
		fail, limit := m.fail500, m.cap
		m.mu.Unlock()
		if fail {
			http.Error(w, "boom", http.StatusInternalServerError)
			return
		}
		rng := r.Header.Get("Range")
		if rng == "" {
			_, _ = w.Write(make([]byte, 100_000))
			return
		}
		var from, to int64
		if _, err := parseRange(rng, &from, &to); err != nil {
			http.Error(w, "range", http.StatusBadRequest)
			return
		}
		if limit > 0 && from >= limit {
			select {
			case <-m.release:
			case <-r.Context().Done():
			}
			return
		}
		if limit > 0 && to >= limit {
			to = limit - 1
		}
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(make([]byte, to-from+1))
	})
	// Silo selects the device's Direct state by X-Silo-Device-Id: a request without it is refused and noted.
	guarded := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/v2/") && r.Header.Get("X-Silo-Device-Id") == "" {
			m.mu.Lock()
			m.noDevice = append(m.noDevice, r.Method+" "+r.URL.Path)
			m.mu.Unlock()
			http.Error(w, "device header", http.StatusBadRequest)
			return
		}
		mux.ServeHTTP(w, r)
	})
	if useTLS {
		srv := httptest.NewUnstartedServer(guarded)
		srv.EnableHTTP2 = true
		srv.StartTLS()
		pool := x509.NewCertPool()
		pool.AddCert(srv.Certificate())
		m.srv, m.tlsConf = srv, &tls.Config{RootCAs: pool}
	} else {
		m.srv = httptest.NewServer(guarded)
	}
	t.Cleanup(func() {
		select {
		case <-m.release:
		default:
			close(m.release)
		}
		m.srv.Close()
	})
	return m
}

// parseRange reads "bytes=<from>-<to>" into from and to.
func parseRange(rng string, from, to *int64) (int, error) {
	a, b, _ := strings.Cut(strings.TrimPrefix(rng, "bytes="), "-")
	f, err := strconv.ParseInt(a, 10, 64)
	if err != nil {
		return 0, err
	}
	t, err := strconv.ParseInt(b, 10, 64)
	if err != nil {
		return 0, err
	}
	*from, *to = f, t
	return 2, nil
}

// set changes the mock's settings while its handlers may be running.
func (m *mock) set(f func()) {
	m.mu.Lock()
	defer m.mu.Unlock()
	f()
}

// seen returns what the mock has received so far.
func (m *mock) seen() (enrolls int, enrollBodies, starts []map[string]any) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.enrolls, append([]map[string]any(nil), m.enrollBody...), append([]map[string]any(nil), m.starts...)
}

func (m *mock) request() Request {
	return Request{
		Origin:         m.srv.URL,
		Headers:        map[string]string{"Authorization": secretAuth, "X-Profile-Id": "prof-1"},
		ItemID:         "item1",
		ConnectionPath: "automatic",
	}
}

func (m *mock) config(t *testing.T, script []Op, state string) Config {
	t.Helper()
	req := m.request()
	api := NewAPI(req, m.tlsConf, false)
	t.Cleanup(api.Close)
	return Config{Request: req, Script: script, StateDir: state, API: api, TicketHeader: "Silo-Signaling-Ticket", NodeKeyString: NodeKeyString}
}

// fakeLauncher stands in for the engine: its session reports the path it is given
// and sends requests straight to the mock.
type fakeLauncher struct {
	path    string
	doErr   bool          // the session's Do fails with an error that names the request URL
	block   chan struct{} // Launch waits for it to close, when set
	mu      sync.Mutex
	configs []LaunchConfig
	session *fakeSession
}

type fakeSession struct {
	path      string
	doErr     bool
	pathCalls atomic.Int32
	closed    atomic.Bool
}

func (s *fakeSession) Path() string { s.pathCalls.Add(1); return s.path }
func (s *fakeSession) Do(req *http.Request) (*http.Response, error) {
	if s.doErr {
		// A gateway URL carries its token in the path.
		u := *req.URL
		u.Path = "/d/" + secretPath + u.Path
		return nil, &url.Error{Op: "Get", URL: u.String(), Err: errors.New("connection refused")}
	}
	return http.DefaultClient.Do(req)
}
func (s *fakeSession) Close() { s.closed.Store(true) }

func (l *fakeLauncher) Launch(_ context.Context, c LaunchConfig) (Session, error) {
	if l.block != nil {
		<-l.block
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.configs = append(l.configs, c)
	l.session = &fakeSession{path: l.path, doErr: l.doErr}
	return l.session, nil
}

func coldScript() []Op { return []Op{{Op: "play", AtS: 0}} }

func TestColdEnrollsOnceAcrossTwoRunsAndPlaysDirect(t *testing.T) {
	m := newMock(t)
	state := t.TempDir()
	var out []string
	for i := 0; i < 2; i++ {
		cfg := m.config(t, []Op{{Op: "detail", AtS: 0}, {Op: "wait", AtS: 0.15}, {Op: "play", AtS: 0.15}}, state)
		l := &fakeLauncher{path: "direct"}
		cfg.Launcher = l
		rec := RunCold(context.Background(), cfg)
		if !rec.Complete || rec.Error != "" {
			t.Fatalf("run %d: %+v", i, rec)
		}
		if rec.FirstMedia == nil || rec.FirstMedia.Status != 200 || rec.FirstMedia.Route != "direct" {
			t.Errorf("run %d: first_media = %+v, want 200 over direct", i, rec.FirstMedia)
		}
		if len(rec.Plans) != 1 || rec.Plans[0].MediaTransport != "direct" || rec.Plans[0].Operation != "start" {
			t.Errorf("run %d: plans = %+v", i, rec.Plans)
		}
		if len(rec.AdviceAtPost) != 1 || rec.AdviceAtPost[0].Advice != "direct" || rec.AdviceAtPost[0].Path != "direct" {
			t.Errorf("run %d: advice_at_post = %+v", i, rec.AdviceAtPost)
		}
		if rec.BytesDirect != 100_000 || rec.BytesRegular != 0 {
			t.Errorf("run %d: bytes direct %d regular %d, want 100000 and 0", i, rec.BytesDirect, rec.BytesRegular)
		}
		if len(l.configs) != 1 || l.configs[0].Ticket != secretTicket || l.configs[0].CoordinationURL != m.srv.URL+"/api/v2/direct/coord" || len(l.configs[0].Key) != 32 {
			t.Errorf("run %d: the engine launched with %+v", i, l.configs)
		}
		if !l.session.closed.Load() {
			t.Errorf("run %d: the engine was not closed", i)
		}
		var b strings.Builder
		_ = Print(&b, rec)
		out = append(out, b.String())
	}
	enrolls, bodies, starts := m.seen()
	if enrolls != 1 {
		t.Errorf("%d enrollments across two runs with one state folder, want 1", enrolls)
	}
	if got, _ := bodies[0]["node_key"].(string); got != NodeKeyString(mustKey(t, state)) || bodies[0]["connection_path"] != "automatic" {
		t.Errorf("the enrollment body is %v", bodies[0])
	}
	if len(starts) != 2 {
		t.Fatalf("%d starts, want 2", len(starts))
	}
	s := starts[0]
	if s["installation_id"] != "inst-1" || s["file_id"] != "7" || s["profile_id"] != "prof-1" || s["media_transport"] != "direct" || len(s["playback_attempt_id"].(string)) < 8 {
		t.Errorf("the start body is %v", s)
	}
	if starts[0]["playback_attempt_id"] == starts[1]["playback_attempt_id"] {
		t.Error("two runs reused one playback attempt ID")
	}
	for _, o := range out {
		noSecrets(t, o)
	}
}

func TestColdReadsThePathOnceAtEncodeWithoutWaiting(t *testing.T) {
	m := newMock(t)
	l := &fakeLauncher{path: "direct", block: make(chan struct{})}
	// The engine is released only once the start is posted: the path was read before that.
	m.set(func() { m.onStart = func() { close(l.block) } })
	cfg := m.config(t, coldScript(), t.TempDir())
	cfg.Launcher = l
	rec := RunCold(context.Background(), cfg)
	if !rec.Complete {
		t.Fatalf("%+v", rec)
	}
	if len(rec.AdviceAtPost) != 1 || rec.AdviceAtPost[0].Advice != "regular" || rec.AdviceAtPost[0].Path != "none" {
		t.Errorf("advice_at_post = %+v, want regular with no path yet", rec.AdviceAtPost)
	}
	if len(rec.AdviceAtPost) == 1 && rec.AdviceAtPost[0].AtMS > 200 {
		t.Errorf("advice was read at %d ms: the path read must not wait for the engine", rec.AdviceAtPost[0].AtMS)
	}
	if rec.Plans[0].MediaTransport != "regular" || rec.FirstMedia.Route != "regular" {
		t.Errorf("a start posted before the engine was up must play regular: %+v %+v", rec.Plans, rec.FirstMedia)
	}
	if n := l.session.pathCalls.Load(); n != 0 {
		t.Errorf("Path was read %d times, want none: the engine was not up at encode", n)
	}
	if _, _, starts := m.seen(); starts[0]["media_transport"] != "regular" {
		t.Errorf("the start asked for %v, want regular", starts[0]["media_transport"])
	}
}

func TestColdPathIsReadOnceWhenTheEngineIsUp(t *testing.T) {
	m := newMock(t)
	l := &fakeLauncher{path: "direct"}
	cfg := m.config(t, []Op{{Op: "hold_engine", AtS: 0}, {Op: "play", AtS: 0.2}}, t.TempDir())
	cfg.Launcher = l
	rec := RunCold(context.Background(), cfg)
	if !rec.Complete || l.session.pathCalls.Load() != 1 {
		t.Errorf("complete %v, Path read %d times, want once", rec.Complete, l.session.pathCalls.Load())
	}
}

func TestColdForcedRegularPostsRegularEvenOnADirectPath(t *testing.T) {
	m := newMock(t)
	cfg := m.config(t, []Op{{Op: "hold_engine", AtS: 0}, {Op: "play", AtS: 0.2}}, t.TempDir())
	cfg.ForcedRegular = true
	cfg.API = NewAPI(cfg.Request, nil, true)
	t.Cleanup(cfg.API.Close)
	cfg.Launcher = &fakeLauncher{path: "direct"}
	rec := RunCold(context.Background(), cfg)
	if _, _, starts := m.seen(); !rec.Complete || len(starts) != 1 || starts[0]["media_transport"] != "regular" {
		t.Fatalf("complete %v, starts %v", rec.Complete, starts)
	}
	if rec.FirstMedia.Route != "regular" || rec.BytesRegular != 100_000 || len(rec.RegularProtocols) != 1 || rec.RegularProtocols[0] != "HTTP/1.1" {
		t.Errorf("first_media %+v bytes regular %d protocols %v", rec.FirstMedia, rec.BytesRegular, rec.RegularProtocols)
	}
}

func TestAFailedRunPrintsItsRecordAndNoSecret(t *testing.T) {
	m := newMock(t)
	m.set(func() { m.fail500 = true })
	cfg := m.config(t, coldScript(), t.TempDir())
	cfg.Launcher = &fakeLauncher{path: "none"}
	rec := RunCold(context.Background(), cfg)
	if rec.Complete || !strings.Contains(rec.Error, "HTTP 500") || rec.FirstMedia == nil || rec.FirstMedia.Status != 500 {
		t.Errorf("record = %+v, want an incomplete record that names the status", rec)
	}
	var b strings.Builder
	if err := Print(&b, rec); err != nil {
		t.Fatal(err)
	}
	noSecrets(t, b.String())
	var back map[string]any
	if err := json.Unmarshal([]byte(b.String()), &back); err != nil || back["complete"] != false {
		t.Errorf("the output is not one JSON object with complete false: %v %s", err, b.String())
	}
}

func TestColdMediaErrorHoldsNoQuery(t *testing.T) {
	m := newMock(t)
	cfg := m.config(t, []Op{{Op: "hold_engine", AtS: 0}, {Op: "play", AtS: 0.2}}, t.TempDir())
	cfg.Launcher = &fakeLauncher{path: "direct", doErr: true}
	rec := RunCold(context.Background(), cfg)
	if rec.Complete || !strings.Contains(rec.Error, "first media GET") {
		t.Fatalf("record = %+v, want an incomplete record from the failed media GET", rec)
	}
	var b strings.Builder
	_ = Print(&b, rec)
	noSecrets(t, b.String())
	noSecrets(t, rec.Error)
}

// noSecrets fails the test when s holds anything the driver must never print.
func noSecrets(t *testing.T, s string) {
	t.Helper()
	for _, bad := range []string{"HEADERSECRET", secretPlan, secretQuery, secretTicket, secretGateway, secretPath, "st=", "Bearer"} {
		if strings.Contains(s, bad) {
			t.Errorf("the output holds %q: %s", bad, s)
		}
	}
}

func mustKey(t *testing.T, dir string) []byte {
	t.Helper()
	key, _, err := openState(dir)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

// fakeFacade stands in for silodirect.Client: it raises an enroll action until a ticket
// arrives and returns each plan unchanged, with the executor it is given.
type fakeFacade struct {
	mu          sync.Mutex
	executor    string
	gateway     string // the base URL a gateway plan's media is moved to
	gatewayPath string // a path in front of the plan's stream path, as a gateway token is
	path        string // the path class Status reports; regular when empty
	pending     bool
	extra       []string // actions the test adds, as JSON
	tickets     []string
	readings    []string
	opened      []string
	closed      atomic.Bool
	key         []byte
}

func (f *fakeFacade) SetCapability(string) error { return nil }
func (f *fakeFacade) SetConnectionPath(string)   {}
func (f *fakeFacade) SetTicket(id, ticket string, _ int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pending = false
	f.tickets = append(f.tickets, id+":"+ticket)
	return nil
}
func (f *fakeFacade) EnrollFailed(string, string) error { return nil }
func (f *fakeFacade) NoteIntent(string)                 {}
func (f *fakeFacade) MediaTransport() string            { return "regular" }
func (f *fakeFacade) OpenPlan(plan string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.opened = append(f.opened, plan)
	var p map[string]any
	_ = json.Unmarshal([]byte(plan), &p)
	if f.executor == "gateway" {
		p["stream"].(map[string]any)["url"] = f.gateway + f.gatewayPath + "/api/v2/stream/" + session1 + "?st=" + secretQuery
	}
	b, _ := json.Marshal(map[string]any{"plan": p, "executor": f.executor, "require_http11": false})
	return string(b), nil
}
func (f *fakeFacade) ClosePlan(string) {}
func (f *fakeFacade) RecordReading(r string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.readings = append(f.readings, r)
	return nil
}
func (f *fakeFacade) Status() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	actions := append([]string{}, f.extra...)
	if f.pending {
		actions = append(actions, `{"id":"a1","type":"enroll","generation":1,"enroll_id":"e1","reason":"missing","node_key":"nodekey:`+strings.Repeat("ab", 32)+`","connection_path":"automatic"}`)
	}
	path := f.path
	if path == "" {
		path = "regular"
	}
	return `{"generation":1,"engine":"active","path":"` + path + `","advice":"regular","advice_reason":"","facts":[],"low_power":false,"actions":[` + strings.Join(actions, ",") + `]}`
}
func (f *fakeFacade) WaitChange(ms int64) (int64, error) {
	time.Sleep(min(time.Duration(ms), 20) * time.Millisecond)
	if f.closed.Load() {
		return 0, io.EOF
	}
	return 1, nil
}
func (f *fakeFacade) NodeKey() []byte { return f.key }
func (f *fakeFacade) Close() error    { f.closed.Store(true); return nil }

func (f *fakeFacade) addAction(js string) {
	f.mu.Lock()
	f.extra = append(f.extra, js)
	f.mu.Unlock()
}

func (m *mock) playConfig(t *testing.T, script []Op, state string, f *fakeFacade) Config {
	cfg := m.config(t, script, state)
	cfg.NewFacade = func([]byte, Request) (Facade, error) { return f, nil }
	return cfg
}

func TestPlayStallShowsInTheRecord(t *testing.T) {
	m := newMock(t)
	// 2.1 MB is 2.1 s of media at 8000 kbps: the player starts at 2 s, plays dry at about 2.1 s, and the
	// mock then holds the next read. The stop comes half a second after.
	m.set(func() { m.cap = 2_100_000 })
	f := &fakeFacade{executor: "app", pending: true}
	cfg := m.playConfig(t, []Op{{Op: "play", AtS: 0}, {Op: "stop", AtS: 2.8}}, t.TempDir(), f)
	rec := RunPlay(context.Background(), cfg)
	if !rec.Complete {
		t.Fatalf("%+v", rec)
	}
	if rec.StartupS <= 0 || rec.StartupS > 1 {
		t.Errorf("startup_s = %v, want a short positive startup", rec.StartupS)
	}
	if len(rec.Stalls) != 1 || rec.Stalls[0].MS < 300 || rec.Stalls[0].AtMS < 1900 {
		t.Errorf("stalls = %+v, want one stall of at least 300 ms starting near 2.1 s", rec.Stalls)
	}
	if rec.StallTotalS < 0.3 {
		t.Errorf("stall_total_s = %v, want the stall's length", rec.StallTotalS)
	}
	if len(rec.Plans) != 1 || rec.Plans[0].Operation != "start" || rec.Plans[0].Executor != "app" || rec.Plans[0].MediaTransport != "regular" {
		t.Errorf("plans = %+v", rec.Plans)
	}
	if len(rec.AdviceAtPost) != 1 || rec.AdviceAtPost[0].Advice != "regular" {
		t.Errorf("advice_at_post = %+v", rec.AdviceAtPost)
	}
	if rec.BytesRegular != 2_100_000 || rec.BytesDirect != 0 || len(rec.RegularProtocols) != 1 {
		t.Errorf("bytes regular %d direct %d protocols %v", rec.BytesRegular, rec.BytesDirect, rec.RegularProtocols)
	}
	if !strings.Contains(string(rec.StatusFinal), `"actions":[]`) || !f.closed.Load() {
		t.Errorf("status_final = %s, facade closed %v", rec.StatusFinal, f.closed.Load())
	}
	var b strings.Builder
	_ = Print(&b, rec)
	noSecrets(t, b.String())
	if len(f.tickets) != 1 || !strings.HasPrefix(f.tickets[0], "e1:"+secretTicket) {
		t.Errorf("tickets handed to the facade: %v", f.tickets)
	}
}

func TestPlayEnrollsOnceAcrossTwoRunsWithOneState(t *testing.T) {
	m := newMock(t)
	state := t.TempDir()
	for i := 0; i < 2; i++ {
		f := &fakeFacade{executor: "app", pending: true}
		rec := RunPlay(context.Background(), m.playConfig(t, []Op{{Op: "wait", AtS: 0.3}, {Op: "stop", AtS: 0.3}}, state, f))
		if !rec.Complete {
			t.Fatalf("run %d: %+v", i, rec)
		}
		f.mu.Lock()
		if len(f.tickets) != 1 {
			t.Errorf("run %d: tickets %v, want the facade answered once", i, f.tickets)
		}
		f.mu.Unlock()
	}
	enrolls, bodies, _ := m.seen()
	if enrolls != 1 {
		t.Errorf("%d enrollments across two runs with one state, want 1", enrolls)
	}
	if got, _ := bodies[0]["node_key"].(string); got != "nodekey:"+strings.Repeat("ab", 32) {
		t.Errorf("the enrollment carried node_key %q, want the one the facade's action named", got)
	}
}

func TestPlayGatewayPlanCountsDirectBytes(t *testing.T) {
	m := newMock(t)
	f := &fakeFacade{executor: "gateway", gateway: m.srv.URL, pending: true}
	rec := RunPlay(context.Background(), m.playConfig(t, []Op{{Op: "play", AtS: 0}, {Op: "stop", AtS: 0.4}}, t.TempDir(), f))
	if !rec.Complete || rec.BytesDirect == 0 || rec.BytesRegular != 0 || rec.Plans[0].Executor != "gateway" {
		t.Errorf("record = %+v, want direct bytes only through a gateway plan", rec)
	}
}

func TestPlayReplanActionPostsARegularReplanAndReopensTheMedia(t *testing.T) {
	m := newMock(t)
	f := &fakeFacade{executor: "app", pending: true}
	cfg := m.playConfig(t, []Op{{Op: "play", AtS: 0}, {Op: "wait", AtS: 0.3}, {Op: "stop", AtS: 0.6}}, t.TempDir(), f)
	go func() {
		time.Sleep(200 * time.Millisecond)
		f.addAction(`{"id":"a2","type":"replan","generation":2,"plan_id":"plan:direct0001","media_transport":"regular","require_http11":true,"reason":"path_lost"}`)
	}()
	// The first plan is asked as direct so that the replan names it.
	f2 := &directFacade{fakeFacade: f}
	cfg.NewFacade = func([]byte, Request) (Facade, error) { return f2, nil }
	rec := RunPlay(context.Background(), cfg)
	if !rec.Complete {
		t.Fatalf("%+v", rec)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.replans) != 1 || m.replans[0]["media_transport"] != "regular" || m.replans[0]["operation"] != "failure_recovery" || m.replans[0]["failed_plan_id"] != "plan:direct0001" {
		t.Fatalf("replans = %v", m.replans)
	}
	if len(rec.Plans) != 2 || rec.Plans[1].Operation != "replan" || rec.Plans[1].MediaTransport != "regular" {
		t.Errorf("plans = %+v, want the start then the replan", rec.Plans)
	}
	if len(rec.Actions) == 0 || rec.Actions[len(rec.Actions)-1].Type != "replan" || rec.Actions[len(rec.Actions)-1].Reason != "path_lost" {
		t.Errorf("actions = %+v", rec.Actions)
	}
}

// directFacade advises direct, so the mock's plan is a direct one.
type directFacade struct{ *fakeFacade }

func (directFacade) MediaTransport() string { return "direct" }

func TestPlayStopDirectOnlyEndsTheRunIncomplete(t *testing.T) {
	m := newMock(t)
	f := &fakeFacade{executor: "app", pending: true}
	cfg := m.playConfig(t, []Op{{Op: "play", AtS: 0}, {Op: "wait", AtS: 0.5}, {Op: "stop", AtS: 0.5}}, t.TempDir(), f)
	go func() {
		time.Sleep(150 * time.Millisecond)
		f.addAction(`{"id":"a3","type":"stop_direct_only","generation":2,"plan_id":"plan:regular0001"}`)
	}()
	rec := RunPlay(context.Background(), cfg)
	if rec.Complete || !strings.Contains(rec.Error, "stop_direct_only") {
		t.Errorf("record = %+v, want an incomplete record that names stop_direct_only", rec)
	}
}

func TestPlayRegularSampleActionRecordsAReading(t *testing.T) {
	m := newMock(t)
	f := &fakeFacade{executor: "app", pending: true}
	cfg := m.playConfig(t, []Op{{Op: "play", AtS: 0}, {Op: "stop", AtS: 0.5}}, t.TempDir(), f)
	go func() {
		time.Sleep(150 * time.Millisecond)
		f.addAction(`{"id":"a4","type":"regular_sample","generation":2,"sample_id":"s1","plan_id":"plan:regular0001","max_bytes":65536,"max_ms":3000,"require_http11":false}`)
	}()
	rec := RunPlay(context.Background(), cfg)
	f.mu.Lock()
	defer f.mu.Unlock()
	if !rec.Complete || len(f.readings) != 1 {
		t.Fatalf("complete %v readings %v", rec.Complete, f.readings)
	}
	var r struct {
		Class    string `json:"class"`
		Source   string `json:"source"`
		SampleID string `json:"sample_id"`
		Bytes    int64  `json:"bytes"`
	}
	if err := json.Unmarshal([]byte(f.readings[0]), &r); err != nil || r.Class != "regular" || r.Source != "sample" || r.SampleID != "s1" || r.Bytes != 65536 {
		t.Errorf("the reading is %s (%v)", f.readings[0], err)
	}
}

// A plan the core cannot open leaves its fallback queued: OpenPlan answers plan_not_runnable with the replan action already raised.
type notRunnableFacade struct {
	*fakeFacade
	once sync.Once
}

func (*notRunnableFacade) MediaTransport() string { return "direct" }

func (n *notRunnableFacade) OpenPlan(plan string) (string, error) {
	refused := false
	n.once.Do(func() { refused = true })
	if refused {
		n.addAction(`{"id":"a2","type":"replan","generation":2,"plan_id":"plan:direct0001","media_transport":"regular","require_http11":false,"reason":"path_lost"}`)
		return "", errors.New("plan_not_runnable")
	}
	return n.fakeFacade.OpenPlan(plan)
}

func TestPlayFallbackQueuedDuringTheOpenIsNotLost(t *testing.T) {
	m := newMock(t)
	f := &notRunnableFacade{fakeFacade: &fakeFacade{executor: "app", pending: true}}
	cfg := m.playConfig(t, []Op{{Op: "play", AtS: 0}, {Op: "wait", AtS: 0.8}, {Op: "stop", AtS: 0.8}}, t.TempDir(), f.fakeFacade)
	cfg.NewFacade = func([]byte, Request) (Facade, error) { return f, nil }
	rec := RunPlay(context.Background(), cfg)
	m.mu.Lock()
	defer m.mu.Unlock()
	if !rec.Complete || len(m.replans) != 1 || m.replans[0]["failed_plan_id"] != "plan:direct0001" || len(rec.Plans) != 1 || rec.Plans[0].Operation != "replan" {
		t.Errorf("complete %v (%s), replans %v, plans %+v, want the queued fallback replan after plan_not_runnable", rec.Complete, rec.Error, m.replans, rec.Plans)
	}
}

func TestPlayDirectOnlyRefusesARegularPlanAndStops(t *testing.T) {
	for _, tc := range []struct{ name, path string }{{"no local route", "regular"}, {"a local route covers it", "local"}} {
		m := newMock(t)
		f := &fakeFacade{executor: "app", pending: true, path: tc.path}
		cfg := m.playConfig(t, []Op{{Op: "play", AtS: 0}, {Op: "stop", AtS: 0.5}}, t.TempDir(), f)
		cfg.Request.ConnectionPath = "direct_only"
		rec := RunPlay(context.Background(), cfg)
		f.mu.Lock()
		opened := len(f.opened)
		f.mu.Unlock()
		if tc.path == "local" {
			if !rec.Complete || rec.BytesRegular == 0 {
				t.Errorf("%s: record %+v, want a complete run that read regular bytes", tc.name, rec)
			}
		} else if rec.Complete || !strings.Contains(rec.Error, "stop_direct_only") || rec.BytesRegular != 0 || opened != 0 {
			t.Errorf("%s: record %+v with %d plans opened, want an incomplete stop_direct_only run that read no regular bytes", tc.name, rec, opened)
		}
	}
}

func TestEveryRequestCarriesTheDeviceID(t *testing.T) {
	m := newMock(t)
	cold := m.config(t, []Op{{Op: "detail", AtS: 0}, {Op: "play", AtS: 0.1}}, t.TempDir())
	cold.Launcher = &fakeLauncher{path: "none"}
	RunCold(context.Background(), cold)
	f := &fakeFacade{executor: "app", pending: true}
	RunPlay(context.Background(), m.playConfig(t, []Op{{Op: "play", AtS: 0}, {Op: "stop", AtS: 0.3}}, t.TempDir(), f))
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.noDevice) != 0 {
		t.Errorf("requests without X-Silo-Device-Id: %v", m.noDevice)
	}
	if len(m.starts) != 2 {
		t.Errorf("%d starts reached the server, want 2", len(m.starts))
	}
}

func TestPlayStartupCountsFromThePlayOp(t *testing.T) {
	m := newMock(t)
	m.set(func() { m.onStart = func() { time.Sleep(400 * time.Millisecond) } })
	f := &fakeFacade{executor: "app", pending: true}
	rec := RunPlay(context.Background(), m.playConfig(t, []Op{{Op: "play", AtS: 0}, {Op: "stop", AtS: 1.5}}, t.TempDir(), f))
	if !rec.Complete || rec.StartupS < 0.4 {
		t.Errorf("startup_s = %v (complete %v), want at least the 0.4 s the start request took", rec.StartupS, rec.Complete)
	}
}

func TestPlayThatNeverFillsItsFirstBufferIsIncomplete(t *testing.T) {
	m := newMock(t)
	m.set(func() { m.cap = 1000 })
	f := &fakeFacade{executor: "app", pending: true}
	rec := RunPlay(context.Background(), m.playConfig(t, []Op{{Op: "play", AtS: 0}, {Op: "stop", AtS: 0.5}}, t.TempDir(), f))
	if rec.Complete || !strings.Contains(rec.Error, "first buffer") {
		t.Errorf("record = %+v, want an incomplete record that says the player never filled its first buffer", rec)
	}
}

func TestPlayGatewayReadFailureHoldsNoToken(t *testing.T) {
	old := maxFetchFailures
	maxFetchFailures = 2
	t.Cleanup(func() { maxFetchFailures = old })
	m := newMock(t)
	dead := httptest.NewServer(http.NotFoundHandler())
	gateway := dead.URL
	dead.Close()
	f := &fakeFacade{executor: "gateway", gateway: gateway, gatewayPath: "/d/" + secretGateway, pending: true}
	rec := RunPlay(context.Background(), m.playConfig(t, []Op{{Op: "play", AtS: 0}, {Op: "stop", AtS: 1}}, t.TempDir(), f))
	if rec.Complete || !strings.Contains(rec.Error, "media reads keep failing") {
		t.Fatalf("record = %+v, want an incomplete run from the failed gateway reads", rec)
	}
	var b strings.Builder
	_ = Print(&b, rec)
	noSecrets(t, b.String())
}

func TestSampleHonorsRequireHTTP11AndTheClientsKeepTheirOwnTLSConfig(t *testing.T) {
	m := newMockTLS(t)
	f := &fakeFacade{executor: "app", pending: true}
	cfg := m.playConfig(t, []Op{{Op: "play", AtS: 0}, {Op: "wait", AtS: 0.7}, {Op: "stop", AtS: 0.7}}, t.TempDir(), f)
	go func() {
		time.Sleep(250 * time.Millisecond)
		f.addAction(`{"id":"a4","type":"regular_sample","generation":2,"sample_id":"s1","plan_id":"plan:regular0001","max_bytes":65536,"max_ms":3000,"require_http11":true}`)
		f.addAction(`{"id":"a5","type":"regular_sample","generation":3,"sample_id":"s2","plan_id":"plan:regular0001","max_bytes":65536,"max_ms":3000,"require_http11":false}`)
	}()
	RunPlay(context.Background(), cfg)
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.readings) != 2 {
		t.Fatalf("readings = %v, want one per sample", f.readings)
	}
	want := map[string]string{"s1": "h1", "s2": "h2"}
	for _, raw := range f.readings {
		var r struct {
			SampleID string `json:"sample_id"`
			Protocol string `json:"protocol"`
		}
		if err := json.Unmarshal([]byte(raw), &r); err != nil || r.Protocol != want[r.SampleID] {
			t.Errorf("sample %s read over %q, want %q (%v)", r.SampleID, r.Protocol, want[r.SampleID], err)
		}
	}
}

func TestSampleOfAnErrorStatusIsNoReading(t *testing.T) {
	m := newMock(t)
	f := &fakeFacade{executor: "app", pending: true}
	cfg := m.playConfig(t, []Op{{Op: "play", AtS: 0}, {Op: "wait", AtS: 0.8}, {Op: "stop", AtS: 0.8}}, t.TempDir(), f)
	go func() {
		time.Sleep(250 * time.Millisecond)
		m.set(func() { m.fail500 = true })
		f.addAction(`{"id":"a4","type":"regular_sample","generation":2,"sample_id":"s1","plan_id":"plan:regular0001","max_bytes":65536,"max_ms":3000,"require_http11":false}`)
	}()
	RunPlay(context.Background(), cfg)
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.readings) != 0 {
		t.Errorf("an HTTP 500 sample gave readings %v, want none", f.readings)
	}
}
