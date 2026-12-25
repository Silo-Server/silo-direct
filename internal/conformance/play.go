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
	"sync"
	"sync/atomic"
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
	RefreshCapability(doc string) error
	SetConnectionPath(path string)
	SetTicket(enrollID, ticket string, expiresAtUnixMs int64) error
	EnrollFailed(enrollID, code string) error
	NoteIntent(kind string)
	MediaTransport(callID int64) (string, error)
	Cancel(callID int64)
	StagePlan(callID int64, plan, authorization string) (string, error)
	ActivatePlan(handle string) error
	DiscardPlan(handle string)
	ClosePlan(handle string)
	Status() string
	WaitChange(timeoutMs int64) (int64, error)
	NodeKey() []byte
	Close() error
}

// adviceDoc is the facade's answer to MediaTransport.
type adviceDoc struct {
	MediaTransport string `json:"media_transport"`
	Reason         string `json:"reason"`
	Stop           bool   `json:"stop"`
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
}

// current is the plan the player reads from.
type current struct {
	info     planInfo // the plan as the server sent it
	url      *url.URL // where its media is read now
	executor string
	http11   bool            // the plan asks for HTTP/1.1 on regular reads
	version  int             // changes with every plan and every seek
	opened   json.RawMessage // the plan as the facade returned it, with the URLs of the executor it runs on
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
	// banked is how many plays have put their numbers in the record.
	banked int
	// opened is the handle of the plan the facade has open for the play in progress, or "".
	opened string
	// calls numbers the facade calls that can be cancelled.
	calls atomic.Int64
	// playCtx is the play in progress's context: its clock, its reader and the plans it opens end with it. stopPlay cancels it, and playWG waits
	// for the clock and the reader. A play's context exists before its first plan opens, so an action that open queues can name it.
	playCtx  context.Context
	stopPlay context.CancelFunc
	playWG   sync.WaitGroup
	// cancelRead ends the media request in flight, when a seek or a new plan makes it stale.
	cancelRead context.CancelFunc
	// endRun cancels the run's context. directStop is set, with the failure, when a stop_direct_only action did so.
	endRun     context.CancelFunc
	directStop bool
	// openMu holds one plan open at a time, lets a replan wait for the open that queued it, and orders every plan's installation against endPlay's
	// cancelling of its play.
	openMu sync.Mutex
}

// errPlayEnded says a plan's play ended before the plan was installed.
var errPlayEnded = errors.New("the play ended")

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
	r.sess = session{profileID: c.Request.Header("X-Profile-Id")}
	closed := false
	defer func() {
		if !closed {
			_ = f.Close()
		}
	}()
	if err := r.applyCapability(ctx, f.SetCapability); err != nil {
		return err
	}
	f.SetConnectionPath(c.Request.ConnectionPath)
	if r.sess.installationID, err = c.API.Installation(ctx); err != nil {
		return err
	}

	runCtx, cancel := context.WithCancel(ctx)
	r.endRun = cancel
	var wg sync.WaitGroup
	defer func() { cancel(); wg.Wait(); r.playWG.Wait() }()
	// A stop_direct_only action cancels the run, and with it the play's clock and reader, and records its error. Whatever op the run was in then, end
	// the play as a stop op does, so its plan closes and the facade's route ends, and return the action's error.
	defer func() {
		if closed || !r.directStopped() {
			return
		}
		if perr := r.endPlay(); perr != nil {
			r.fail(perr)
		}
		err = r.end(&closed)
	}()
	wg.Go(func() { r.pump(runCtx) })

	t0 := time.Now()
	rec.restart(t0)
	for i, op := range c.Script {
		if err := sleepUntil(runCtx, t0, op.AtS); err != nil {
			return errors.New("the run was cancelled")
		}
		if err := r.failed(); err != nil {
			return err
		}
		switch op.Op {
		case "wait":
		case "stop":
			if i == len(c.Script)-1 {
				return r.end(&closed)
			}
			// A stop with ops after it ends this play only: the app's user backs out of the item and the client lives on.
			if err := r.endPlay(); err != nil {
				r.fail(err)
				return r.end(&closed)
			}
		case "detail":
			f.NoteIntent("detail")
			if err := r.watchFile(runCtx); err != nil {
				return err
			}
		case "hold_engine":
			f.NoteIntent("play")
			wg.Go(func() { r.hold(runCtx) })
		case "play":
			// A play while one is in progress ends that one first, so two readers never feed one player.
			if err := r.endPlay(); err != nil {
				r.fail(err)
				return r.end(&closed)
			}
			if err := r.play(runCtx); err != nil {
				return err
			}
		case "resources":
			if err := r.resources(runCtx); err != nil {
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

// stopDirectOnly answers a stop_direct_only action: the contract says to stop playback, and the satisfying call is ClosePlan. It records the stop as
// the run's error and cancels the run, which ends the play's clock and reader at once; runPlay then closes the plan.
func (r *playRun) stopDirectOnly() {
	r.mu.Lock()
	if r.failure == nil {
		r.failure = errors.New("the direct path is gone and this device never plays regular: stop_direct_only")
	}
	r.directStop = true
	r.mu.Unlock()
	r.endRun()
}

// directStopped reports whether a stop_direct_only action ended the run.
func (r *playRun) directStopped() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.directStop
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

// watchFile reads the watch detail's file ID once, for the first op that needs it.
func (r *playRun) watchFile(ctx context.Context) error {
	id, err := r.api.WatchFileID(ctx, r.c.Request.ItemID)
	if err != nil {
		return err
	}
	r.mu.Lock()
	r.sess.fileID = id
	r.mu.Unlock()
	return nil
}

// bankLocked puts the finished player's numbers in the record: the startup of the first play, and the seeks and stalls of every play. The caller
// holds r.mu and has finished r.pl.
func (r *playRun) bankLocked() {
	pl, base := r.pl, r.rec.ms()-time.Since(r.playAt).Milliseconds()
	first := r.banked == 0
	r.rec.with(func(c *Record) {
		if first {
			c.StartupS = pl.startupS
		}
		c.SeekS += pl.seekS
		c.StallTotalS += pl.stallTotalS
		for _, s := range pl.stalls {
			c.Stalls = append(c.Stalls, Stall{AtMS: base + int64(s.at*1000), MS: int64(s.length * 1000)})
		}
	})
	r.banked++
}

// endPlay ends the play in progress and keeps the run: its clock and reader stop, its numbers go to the record, and its plan closes, so the client's
// engine sees the route end. The next play op starts a new playback attempt. It fails a play whose first buffer never filled, as the end of the run does.
func (r *playRun) endPlay() error {
	r.mu.Lock()
	stop, pl := r.stopPlay, r.pl
	r.stopPlay = nil
	r.mu.Unlock()
	if pl == nil {
		return nil
	}
	// Cancel the play under openMu: a plan being installed finishes first and is closed below, and no plan installs after this, so a replan that
	// outlived the play cannot put its plan in the next one.
	r.openMu.Lock()
	if stop != nil {
		stop()
	}
	r.openMu.Unlock()
	r.playWG.Wait()
	r.mu.Lock()
	pl.finish(time.Since(r.playAt).Seconds())
	r.bankLocked()
	empty, opened := pl.wait == "startup", r.opened
	// The plans of this play are over: an action that names one finds nothing to act on.
	r.pl, r.opened, r.plans = nil, "", map[string]string{}
	r.playCtx = nil
	r.cur = current{version: r.cur.version + 1}
	r.mu.Unlock()
	if opened != "" {
		r.f.ClosePlan(opened)
	}
	if empty {
		return errors.New("the player never filled its first buffer")
	}
	return nil
}

// end finishes the player, takes the final status and closes the facade.
func (r *playRun) end(closed *bool) error {
	r.mu.Lock()
	if r.pl != nil {
		r.pl.finish(time.Since(r.playAt).Seconds())
		r.bankLocked()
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

// applyCapability fetches the capability document and gives it to apply, the facade's SetCapability or RefreshCapability.
func (r *playRun) applyCapability(ctx context.Context, apply func(string) error) error {
	doc, err := r.api.Capability(ctx)
	if err != nil {
		return err
	}
	if err := apply(string(doc)); err != nil {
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
		if err := r.applyCapability(ctx, r.f.RefreshCapability); err != nil {
			r.fail(err)
		}
	case "replan":
		r.replan(a)
	case "stop_direct_only":
		r.stopDirectOnly()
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
func (r *playRun) replan(a actionDoc) {
	// The core queues this action while StagePlan is still running; wait for that open to install the plan it failed on.
	r.openMu.Lock()
	r.openMu.Unlock() //nolint:staticcheck // the empty section is the wait
	r.mu.Lock()
	info, sess, pctx := r.cur.info, r.sess, r.playCtx
	pos := 0.0
	if r.pl != nil {
		pos = r.pl.position
	}
	r.mu.Unlock()
	if pctx == nil || info.ID != a.PlanID {
		return
	}
	// The replan is the play's: it ends with the play, and what it returns after that is dropped.
	dec, err := r.api.Replan(pctx, sess, info, a.MediaTransport, pos)
	if err != nil {
		if pctx.Err() == nil {
			r.fail(err)
		}
		return
	}
	if err := r.open(pctx, dec.PlaybackPlan, "replan"); err != nil && !errors.Is(err, errPlayEnded) {
		r.fail(err)
	}
}

// reopen opens again each plan the gateway lost.
func (r *playRun) reopen(ids []string) {
	for _, id := range ids {
		r.mu.Lock()
		raw, ok := r.plans[id]
		pctx := r.playCtx
		r.mu.Unlock()
		if ok && pctx != nil {
			if err := r.open(pctx, json.RawMessage(raw), "reopen"); err != nil && !errors.Is(err, errPlayEnded) {
				r.fail(err)
			}
		}
	}
}

// errorCode returns the code of a facade error, whose text is JSON ({"code":"<code>","detail":"<detail>"}); "" when the text is not.
func errorCode(err error) string {
	var e struct {
		Code string `json:"code"`
	}
	if json.Unmarshal([]byte(err.Error()), &e) != nil {
		return ""
	}
	return e.Code
}

// localRoute reports whether the facade's active route is the local one.
func (r *playRun) localRoute() bool {
	var st statusDoc
	return json.Unmarshal([]byte(r.f.Status()), &st) == nil && st.Path == "local"
}

// open stages a plan with the facade, activates it and makes the result the plan the player reads. pctx is the play the plan is for: when it has ended, the plan is
// not opened and open returns errPlayEnded.
func (r *playRun) open(pctx context.Context, plan json.RawMessage, operation string) error {
	r.openMu.Lock()
	defer r.openMu.Unlock()
	if pctx.Err() != nil {
		return errPlayEnded
	}
	info, err := readPlan(plan)
	if err != nil {
		return err
	}
	if r.c.Request.ConnectionPath == "direct_only" && info.Transport == "regular" && !r.localRoute() {
		// Rule 5: a direct_only device plays a regular plan only on a URL its local route covers. Silo leaves the refusal to the client.
		r.rec.action("stop_direct_only", "regular_plan")
		return errors.New("the plan is regular and no local route covers it on a direct_only device: stop_direct_only")
	}
	bearer, ok := r.c.Request.Bearer()
	if !ok {
		return errors.New("the request carries no bearer Authorization header to give the facade")
	}
	auth, _ := json.Marshal(map[string]string{"bearer": bearer})
	out, err := facadeCall(pctx, r, func(id int64) (string, error) { return r.f.StagePlan(id, string(plan), string(auth)) })
	if err != nil {
		if errorCode(err) == "plan_not_runnable" {
			r.keepIdentity(info, plan)
			return nil
		}
		if pctx.Err() != nil {
			return errPlayEnded
		}
		return fmt.Errorf("stage plan: %s", redact.Error(err))
	}
	var route struct {
		Plan          json.RawMessage `json:"plan"`
		Executor      string          `json:"executor"`
		RequireHTTP11 bool            `json:"require_http11"`
		Handle        string          `json:"handle"`
	}
	if err := json.Unmarshal([]byte(out), &route); err != nil || route.Handle == "" {
		return errors.New("stage plan: the route is not the expected JSON")
	}
	// The plan is staged: serving starts at ActivatePlan, and a plan the driver will not play is discarded.
	opened, err := readPlan(route.Plan)
	if err != nil {
		r.f.DiscardPlan(route.Handle)
		return err
	}
	var u *url.URL
	if route.Executor == "gateway" {
		if u, err = url.Parse(opened.StreamURL); err != nil || u.Scheme != "http" || u.Hostname() != "127.0.0.1" {
			r.f.DiscardPlan(route.Handle)
			return errors.New("stage plan: a gateway plan's media URL is not a loopback URL")
		}
	} else if u, err = resolveMedia(r.c.Request.Origin, opened.StreamURL); err != nil {
		r.f.DiscardPlan(route.Handle)
		return err
	}
	if pctx.Err() != nil {
		r.f.DiscardPlan(route.Handle)
		return errPlayEnded
	}
	if err := r.f.ActivatePlan(route.Handle); err != nil {
		return fmt.Errorf("activate plan: %s", redact.Error(err))
	}
	r.rec.plan(operation, info.Transport, route.Executor, route.RequireHTTP11)
	r.mu.Lock()
	r.plans[info.ID] = string(plan)
	r.opened = route.Handle
	r.cur = current{info: info, url: u, executor: route.Executor, http11: route.RequireHTTP11, version: r.cur.version + 1, opened: route.Plan}
	r.stopRead()
	r.mu.Unlock()
	return nil
}

// keepIdentity notes a plan the core could not run and has queued the fallback for, so that replan can act on it.
func (r *playRun) keepIdentity(info planInfo, plan json.RawMessage) {
	r.mu.Lock()
	r.plans[info.ID] = string(plan)
	r.cur = current{info: info, version: r.cur.version + 1}
	r.stopRead()
	r.mu.Unlock()
}

// facadeCall runs fn with a new call ID and has the facade cancel that call if ctx ends first.
func facadeCall[T any](ctx context.Context, r *playRun, fn func(callID int64) (T, error)) (T, error) {
	id := r.calls.Add(1)
	stop := context.AfterFunc(ctx, func() { r.f.Cancel(id) })
	defer stop()
	return fn(id)
}

// mediaHeaders returns the headers of a media request of the plan cur. A gateway plan's
// requests carry none of the app's credentials: the gateway adds the bearer and the
// stream headers to every request it forwards. An app plan's request carries the
// request's headers and the plan's own.
func (r *playRun) mediaHeaders(cur current) http.Header {
	if cur.executor == "gateway" {
		return http.Header{}
	}
	return r.api.MediaHeaders(cur.info)
}

// play posts the start and runs the player on the plan it gets.
func (r *playRun) play(ctx context.Context) error {
	// The startup clock starts at the play op: the start request and the plan's open count in startup_s.
	r.mu.Lock()
	r.pl, r.playAt = newPlayer(), time.Now()
	// Every play is a new playback attempt, as a new press of play is.
	r.sess.attemptID = uuid()
	haveFile := r.sess.fileID != ""
	r.mu.Unlock()
	r.f.NoteIntent("play")
	if !haveFile {
		if err := r.watchFile(ctx); err != nil {
			return err
		}
	}
	transport := "regular"
	if !r.c.ForcedRegular {
		out, err := facadeCall(ctx, r, r.f.MediaTransport)
		if err != nil {
			return fmt.Errorf("media transport: %s", redact.Error(err))
		}
		var adv adviceDoc
		if json.Unmarshal([]byte(out), &adv) != nil || adv.MediaTransport != "direct" && adv.MediaTransport != "regular" {
			return errors.New("media transport: the advice is not the expected JSON")
		}
		if adv.Stop {
			// A direct_only device with no Direct path stops: no start is sent, and the stop is the run's error.
			r.rec.action("stop_direct_only", adv.Reason)
			r.stopDirectOnly()
			return r.failed()
		}
		transport = adv.MediaTransport
	}
	r.mu.Lock()
	r.sess.features = clientFeatures(transport)
	sess := r.sess
	r.mu.Unlock()
	var st statusDoc
	_ = json.Unmarshal([]byte(r.f.Status()), &st)
	r.rec.advice(transport, st.Path)
	dec, err := r.api.Start(ctx, sess, transport, 0)
	if err != nil {
		return err
	}
	// The play's context exists before its first plan opens: the open can queue a replan, and that replan belongs to this play.
	pctx, stop := context.WithCancel(ctx)
	r.mu.Lock()
	r.playCtx, r.stopPlay = pctx, stop
	r.mu.Unlock()
	if err := r.open(pctx, dec.PlaybackPlan, "start"); err != nil {
		return err
	}
	r.playWG.Go(func() { r.tick(pctx) })
	r.playWG.Go(func() { r.fetch(pctx) })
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
	req.Header = r.mediaHeaders(cur)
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
