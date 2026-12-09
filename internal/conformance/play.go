package conformance

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/Silo-Server/silo-direct/internal/redact"
)

const (
	// chunkBytes is the most one media request asks for.
	chunkBytes = 512 << 10
	// readPiece is how much of a response the fetcher feeds the player at a time.
	readPiece = 32 << 10
	// tickEvery is how often the player model's clock moves.
	tickEvery = 10 * time.Millisecond
	// holdRenew is how often hold_engine says again that play is committed.
	holdRenew = 10 * time.Second
)

// maxFetchFailures is how many media requests in a row may fail before the run fails. A var so a test can shorten it.
var maxFetchFailures = 50

// Facade is the part of the silodirect client the play mode uses. *silodirect.Client
// implements it; a test passes a fake.
type Facade interface {
	SetCapability(doc string) error
	SetConnectionPath(path string)
	SetTicket(enrollID, ticket string, expiresAtUnixMs int64) error
	EnrollFailed(enrollID, code string) error
	NoteIntent(kind string)
	MediaTransport() string
	OpenPlan(plan string) (string, error)
	ClosePlan(planID string)
	RecordReading(reading string) error
	Status() string
	WaitChange(timeoutMs int64) (int64, error)
	NodeKey() []byte
	Close() error
}

type statusDoc struct {
	Path    string      `json:"path"`
	Advice  string      `json:"advice"`
	Actions []actionDoc `json:"actions"`
}

type actionDoc struct {
	ID             string   `json:"id"`
	Type           string   `json:"type"`
	EnrollID       string   `json:"enroll_id"`
	Reason         string   `json:"reason"`
	NodeKey        string   `json:"node_key"`
	ConnectionPath string   `json:"connection_path"`
	PlanID         string   `json:"plan_id"`
	PlanIDs        []string `json:"plan_ids"`
	MediaTransport string   `json:"media_transport"`
	RequireHTTP11  bool     `json:"require_http11"`
	SampleID       string   `json:"sample_id"`
	MaxBytes       int64    `json:"max_bytes"`
	MaxMs          int64    `json:"max_ms"`
}

// current is the plan the player reads from.
type current struct {
	info     planInfo // the plan as the server sent it
	url      *url.URL // where its media is read now
	executor string
	http11   bool // the plan asks for HTTP/1.1 on regular reads
	version  int  // changes with every plan and every seek
}

type playRun struct {
	c   Config
	rec *recorder
	f   Facade
	api *API

	key  []byte
	sess session

	mu      sync.Mutex
	st      stored
	cur     current
	plans   map[string]string // plan ID to the plan as the server sent it
	handled map[string]bool   // action IDs the run has acted on
	failure error
	pl      *player
	playAt  time.Time
	// cancelRead ends the media request in flight, when a seek or a new plan makes it stale.
	cancelRead context.CancelFunc
	// openMu holds one plan open at a time, and lets a replan wait for the open that queued it.
	openMu sync.Mutex
}

// RunPlay runs the script through the public facade and the player model.
func RunPlay(ctx context.Context, c Config) Record {
	rec := newRecorder(time.Now())
	return finish(rec, runPlay(ctx, c, rec))
}

func runPlay(ctx context.Context, c Config, rec *recorder) (err error) {
	key, st, err := openState(c.StateDir)
	if err != nil {
		return err
	}
	f, err := c.NewFacade(key, c.Request)
	if err != nil {
		return err
	}
	r := &playRun{c: c, rec: rec, f: f, api: c.API, key: key, st: st, plans: map[string]string{}, handled: map[string]bool{}}
	r.sess = session{attemptID: uuid(), profileID: c.Request.Header("X-Profile-Id")}
	closed := false
	defer func() {
		if !closed {
			_ = f.Close()
		}
	}()
	if err := r.refreshCapability(ctx); err != nil {
		return err
	}
	f.SetConnectionPath(c.Request.ConnectionPath)
	if r.sess.installationID, err = c.API.Installation(ctx); err != nil {
		return err
	}

	runCtx, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	defer func() { cancel(); wg.Wait() }()
	wg.Go(func() { r.pump(runCtx) })

	t0 := time.Now()
	rec.restart(t0)
	for _, op := range c.Script {
		if err := sleepUntil(runCtx, t0, op.AtS); err != nil {
			return errors.New("the run was cancelled")
		}
		if err := r.failed(); err != nil {
			return err
		}
		switch op.Op {
		case "wait":
		case "stop":
			return r.end(&closed)
		case "detail":
			f.NoteIntent("detail")
			if r.sess.fileID, err = c.API.WatchFileID(runCtx, c.Request.ItemID); err != nil {
				return err
			}
		case "hold_engine":
			f.NoteIntent("play")
			wg.Go(func() { r.hold(runCtx) })
		case "play":
			if err := r.play(runCtx, &wg); err != nil {
				return err
			}
		case "seek":
			r.mu.Lock()
			if r.pl != nil {
				r.pl.step(time.Since(r.playAt).Seconds())
				r.pl.seek(op.ToS)
			}
			r.cur.version++
			r.stopRead()
			r.mu.Unlock()
		}
	}
	return r.end(&closed)
}

// stopRead ends the media request in flight. Callers hold r.mu.
func (r *playRun) stopRead() {
	if r.cancelRead != nil {
		r.cancelRead()
	}
}

// failed returns the error that ended the run, if one did.
func (r *playRun) failed() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.failure
}

func (r *playRun) fail(err error) {
	r.mu.Lock()
	if r.failure == nil {
		r.failure = err
	}
	r.mu.Unlock()
}

// hold keeps a committed intent alive until the run ends.
func (r *playRun) hold(ctx context.Context) {
	t := time.NewTicker(holdRenew)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			r.f.NoteIntent("play")
		}
	}
}

// end finishes the player, takes the final status and closes the facade.
func (r *playRun) end(closed *bool) error {
	r.mu.Lock()
	if r.pl != nil {
		r.pl.finish(time.Since(r.playAt).Seconds())
		pl, base := r.pl, r.rec.ms()-time.Since(r.playAt).Milliseconds()
		r.rec.with(func(c *Record) {
			c.StartupS, c.SeekS, c.StallTotalS = pl.startupS, pl.seekS, pl.stallTotalS
			for _, s := range pl.stalls {
				c.Stalls = append(c.Stalls, Stall{AtMS: base + int64(s.at*1000), MS: int64(s.length * 1000)})
			}
		})
	}
	err := r.failure
	if err == nil && r.pl != nil && r.pl.wait == "startup" {
		// No plan ever filled the first buffer; a zero startup_s would read as an instant start.
		err = errors.New("the player never filled its first buffer")
	}
	r.mu.Unlock()
	st := r.f.Status()
	r.rec.with(func(c *Record) { c.StatusFinal = json.RawMessage(st) })
	*closed = true
	_ = r.f.Close()
	return err
}

// refreshCapability fetches the capability document and gives it to the facade.
func (r *playRun) refreshCapability(ctx context.Context) error {
	doc, err := r.api.Capability(ctx)
	if err != nil {
		return err
	}
	if err := r.f.SetCapability(string(doc)); err != nil {
		return fmt.Errorf("set capability: %s", redact.Error(err))
	}
	return nil
}

// pump reads the facade's status on every change and acts on each new action.
func (r *playRun) pump(ctx context.Context) {
	for ctx.Err() == nil {
		var st statusDoc
		if json.Unmarshal([]byte(r.f.Status()), &st) == nil {
			for _, a := range st.Actions {
				r.mu.Lock()
				seen := r.handled[a.ID]
				r.handled[a.ID] = true
				r.mu.Unlock()
				if !seen {
					r.act(ctx, a)
				}
			}
		}
		if _, err := r.f.WaitChange(250); err != nil {
			return
		}
	}
}

// act does what one facade action asks.
func (r *playRun) act(ctx context.Context, a actionDoc) {
	r.rec.action(a.Type, a.Reason)
	switch a.Type {
	case "enroll":
		r.enroll(ctx, a)
	case "refresh_capability":
		if err := r.refreshCapability(ctx); err != nil {
			r.fail(err)
		}
	case "replan":
		r.replan(ctx, a)
	case "stop_direct_only":
		r.fail(errors.New("the direct path is gone and this device never plays regular: stop_direct_only"))
	case "regular_sample":
		r.sample(ctx, a)
	case "reopen_plans":
		r.reopen(a.PlanIDs)
	}
}

// enroll answers an enroll action: from the stored enrollment while it holds a
// lease and the reason is a first one, else with the server.
func (r *playRun) enroll(ctx context.Context, a actionDoc) {
	r.mu.Lock()
	st := r.st
	r.mu.Unlock()
	if a.Reason == "missing" && st.usable(a.ConnectionPath, time.Now()) {
		_ = r.f.SetTicket(a.EnrollID, st.Ticket, st.ExpiresAt.UnixMilli())
		return
	}
	e, err := r.api.Enroll(ctx, a.NodeKey, a.ConnectionPath)
	var p *Problem
	switch {
	case errors.As(err, &p):
		_ = r.f.EnrollFailed(a.EnrollID, p.Code)
		return
	case err != nil:
		_ = r.f.EnrollFailed(a.EnrollID, "unavailable")
		return
	}
	next := stored{Enrollment: e, ConnectionPath: a.ConnectionPath}
	if err := saveEnrollment(r.c.StateDir, next); err != nil {
		r.fail(err)
		return
	}
	r.mu.Lock()
	r.st = next
	r.mu.Unlock()
	if k := r.f.NodeKey(); len(k) == 32 {
		_ = os.WriteFile(filepath.Join(r.c.StateDir, nodeKeyFile), []byte(hex.EncodeToString(k)+"\n"), 0o600)
	}
	_ = r.f.SetTicket(a.EnrollID, e.Ticket, e.ExpiresAt.UnixMilli())
}

// replan asks the server for the regular plan that replaces a plan the core gave up on.
func (r *playRun) replan(ctx context.Context, a actionDoc) {
	// The core queues this action while OpenPlan is still running; wait for that open to install the plan it failed on.
	r.openMu.Lock()
	r.openMu.Unlock() //nolint:staticcheck // the empty section is the wait
	r.mu.Lock()
	info := r.cur.info
	pos := 0.0
	if r.pl != nil {
		pos = r.pl.position
	}
	r.mu.Unlock()
	if info.ID != a.PlanID {
		return
	}
	dec, err := r.api.Replan(ctx, r.sess, info, a.MediaTransport, pos)
	if err != nil {
		r.fail(err)
		return
	}
	if err := r.open(dec.PlaybackPlan, "replan"); err != nil {
		r.fail(err)
	}
}

// reopen opens again each plan the gateway lost.
func (r *playRun) reopen(ids []string) {
	for _, id := range ids {
		r.mu.Lock()
		raw, ok := r.plans[id]
		r.mu.Unlock()
		if ok {
			if err := r.open(json.RawMessage(raw), "reopen"); err != nil {
				r.fail(err)
			}
		}
	}
}

// sample reads the bytes a regular_sample action asks for on the app's own stack and
// gives the reading to the facade.
func (r *playRun) sample(ctx context.Context, a actionDoc) {
	r.mu.Lock()
	cur := r.cur
	r.mu.Unlock()
	u, err := resolveMedia(r.c.Request.Origin, cur.info.StreamURL)
	if err != nil {
		return
	}
	sctx, cancel := context.WithTimeout(ctx, time.Duration(a.MaxMs)*time.Millisecond)
	defer cancel()
	req, err := http.NewRequestWithContext(sctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return
	}
	req.Header = r.api.MediaHeaders(cur.info)
	req.Header.Set("Range", fmt.Sprintf("bytes=0-%d", a.MaxBytes-1))
	start := time.Now()
	client := r.api.http
	if a.RequireHTTP11 {
		client = r.api.h1
	}
	res, err := client.Do(req)
	if err != nil {
		return
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK && res.StatusCode != http.StatusPartialContent {
		return // an error body is not speed
	}
	n, _ := io.Copy(io.Discard, res.Body)
	ms := max(time.Since(start).Milliseconds(), 1)
	r.rec.bytes(false, n)
	r.rec.protocol(res.Proto)
	proto := "h2"
	if res.ProtoMajor == 1 {
		proto = "h1"
	}
	reading, _ := json.Marshal(readingJSON{
		Class: "regular", KBPS: n * 8 / ms, Bytes: n, MS: ms, StartedUnixMS: start.UnixMilli(), Lanes: 1, Source: "sample",
		Protocol: proto, LowerBound: sctx.Err() != nil, SampleID: a.SampleID,
	})
	_ = r.f.RecordReading(string(reading))
}

type readingJSON struct {
	Class         string `json:"class"`
	KBPS          int64  `json:"kbps"`
	Bytes         int64  `json:"bytes"`
	MS            int64  `json:"ms"`
	StartedUnixMS int64  `json:"started_unix_ms"`
	Lanes         int    `json:"lanes"`
	Source        string `json:"source"`
	Protocol      string `json:"protocol"`
	LowerBound    bool   `json:"lower_bound"`
	SampleID      string `json:"sample_id"`
}

// localRoute reports whether the facade's active route is the local one.
func (r *playRun) localRoute() bool {
	var st statusDoc
	return json.Unmarshal([]byte(r.f.Status()), &st) == nil && st.Path == "local"
}

// open gives a plan to the facade and makes the result the plan the player reads.
func (r *playRun) open(plan json.RawMessage, operation string) error {
	r.openMu.Lock()
	defer r.openMu.Unlock()
	info, err := readPlan(plan)
	if err != nil {
		return err
	}
	if r.c.Request.ConnectionPath == "direct_only" && info.Transport == "regular" && !r.localRoute() {
		// Rule 5: a direct_only device plays a regular plan only on a URL its local route covers. Silo leaves the refusal to the client.
		r.rec.action("stop_direct_only", "regular_plan")
		return errors.New("the plan is regular and no local route covers it on a direct_only device: stop_direct_only")
	}
	out, err := r.f.OpenPlan(string(plan))
	if err != nil {
		if strings.HasPrefix(err.Error(), "plan_not_runnable") {
			// The core has queued the fallback for this plan; keep its identity so that replan can act on it.
			r.mu.Lock()
			r.plans[info.ID] = string(plan)
			r.cur = current{info: info, version: r.cur.version + 1}
			r.stopRead()
			r.mu.Unlock()
			return nil
		}
		return fmt.Errorf("open plan: %s", redact.Error(err))
	}
	var route struct {
		Plan          json.RawMessage `json:"plan"`
		Executor      string          `json:"executor"`
		RequireHTTP11 bool            `json:"require_http11"`
	}
	if err := json.Unmarshal([]byte(out), &route); err != nil {
		return errors.New("open plan: the route is not the expected JSON")
	}
	opened, err := readPlan(route.Plan)
	if err != nil {
		return err
	}
	var u *url.URL
	if route.Executor == "gateway" {
		if u, err = url.Parse(opened.StreamURL); err != nil || u.Scheme != "http" || u.Hostname() != "127.0.0.1" {
			return errors.New("open plan: a gateway plan's media URL is not a loopback URL")
		}
	} else if u, err = resolveMedia(r.c.Request.Origin, opened.StreamURL); err != nil {
		return err
	}
	r.rec.plan(operation, info.Transport, route.Executor, route.RequireHTTP11)
	r.mu.Lock()
	r.plans[info.ID] = string(plan)
	r.cur = current{info: info, url: u, executor: route.Executor, http11: route.RequireHTTP11, version: r.cur.version + 1}
	r.stopRead()
	r.mu.Unlock()
	return nil
}

// play posts the start and runs the player on the plan it gets.
func (r *playRun) play(ctx context.Context, wg *sync.WaitGroup) error {
	var err error
	// The startup clock starts at the play op: the start request and the plan's open count in startup_s.
	r.mu.Lock()
	r.pl, r.playAt = newPlayer(), time.Now()
	r.mu.Unlock()
	r.f.NoteIntent("play")
	if r.sess.fileID == "" {
		if r.sess.fileID, err = r.api.WatchFileID(ctx, r.c.Request.ItemID); err != nil {
			return err
		}
	}
	transport := "regular"
	if !r.c.ForcedRegular {
		transport = r.f.MediaTransport()
	}
	var st statusDoc
	_ = json.Unmarshal([]byte(r.f.Status()), &st)
	r.rec.advice(transport, st.Path)
	dec, err := r.api.Start(ctx, r.sess, transport, 0)
	if err != nil {
		return err
	}
	if err := r.open(dec.PlaybackPlan, "start"); err != nil {
		return err
	}
	wg.Go(func() { r.tick(ctx) })
	wg.Go(func() { r.fetch(ctx) })
	return nil
}

// tick moves the player's clock.
func (r *playRun) tick(ctx context.Context) {
	t := time.NewTicker(tickEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			r.mu.Lock()
			r.pl.step(time.Since(r.playAt).Seconds())
			r.mu.Unlock()
		}
	}
}

// fetch keeps the player's buffer full: it reads the plan's media in ranges, at the
// byte of the player's position plus what it has buffered, and feeds the player the
// seconds each piece holds.
func (r *playRun) fetch(ctx context.Context) {
	var failures int
	var offset int64
	version := -1
	for ctx.Err() == nil {
		r.mu.Lock()
		cur := r.cur
		room := r.pl.room()
		bytesPerS := float64(cur.info.BitrateKbp) * 125
		if cur.version != version {
			// A new plan or a seek: read from the player's position.
			version = cur.version
			offset = int64(r.pl.position * bytesPerS)
		}
		r.mu.Unlock()
		if bytesPerS <= 0 {
			r.fail(errors.New("the plan names no bitrate"))
			return
		}
		want := min(int64(room*bytesPerS), chunkBytes)
		if cur.url == nil || want < readPiece {
			// No plan is open yet (its fallback is on the way), or the buffer is full.
			sleep(ctx, tickEvery)
			continue
		}
		n, err := r.readRange(ctx, cur, offset, want, bytesPerS, version)
		offset += n
		switch {
		case err == nil:
			failures = 0
		case errors.Is(err, errEnd):
			sleep(ctx, 100*time.Millisecond)
		case ctx.Err() != nil:
			return
		default:
			if failures++; failures > maxFetchFailures {
				r.fail(fmt.Errorf("media reads keep failing: %s", redact.Error(err)))
				return
			}
			sleep(ctx, 100*time.Millisecond)
		}
	}
}

var errEnd = errors.New("end of media")

func sleep(ctx context.Context, d time.Duration) {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
	case <-t.C:
	}
}

// readRange reads one range, feeding the player as pieces arrive, and returns the
// bytes it read. A range request past the end of the media returns errEnd.
func (r *playRun) readRange(ctx context.Context, cur current, offset, n int64, bytesPerS float64, version int) (int64, error) {
	rctx, cancel := context.WithCancel(ctx)
	defer cancel()
	r.mu.Lock()
	r.cancelRead = cancel
	r.mu.Unlock()
	req, err := http.NewRequestWithContext(rctx, http.MethodGet, cur.url.String(), nil)
	if err != nil {
		return 0, errors.New("build the media request")
	}
	req.Header = r.api.MediaHeaders(cur.info)
	req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", offset, offset+n-1))
	direct := cur.executor == "gateway"
	client := r.api.http
	switch {
	case direct:
		client = r.api.loopback
	case cur.http11:
		client = r.api.h1
	}
	res, err := client.Do(req)
	if err != nil {
		return 0, errors.New(redact.Transport(err))
	}
	defer res.Body.Close()
	switch {
	case res.StatusCode == http.StatusRequestedRangeNotSatisfiable:
		return 0, errEnd
	case res.StatusCode != http.StatusOK && res.StatusCode != http.StatusPartialContent:
		return 0, fmt.Errorf("media GET: HTTP %d", res.StatusCode)
	case res.StatusCode == http.StatusOK && offset > 0:
		return 0, errors.New("media GET: the server ignored the range")
	}
	if !direct {
		r.rec.protocol(res.Proto)
	}
	var total int64
	buf := make([]byte, readPiece)
	for {
		m, err := res.Body.Read(buf)
		if m > 0 {
			total += int64(m)
			r.rec.bytes(direct, int64(m))
			r.mu.Lock()
			if r.cur.version == version {
				r.pl.feed(float64(m) / bytesPerS)
			}
			r.mu.Unlock()
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				return total, nil
			}
			return total, errors.New(redact.Transport(err))
		}
	}
}
