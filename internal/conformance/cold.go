package conformance

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/Silo-Server/silo-direct/internal/redact"
)

// mediaReadLimit bounds the first media GET of a cold run.
const mediaReadLimit = 1 << 20

// LaunchConfig is what a Launcher needs to start the engine and coordination.
type LaunchConfig struct {
	Key             []byte          // 32-byte node private key
	Capability      json.RawMessage // the capability document, as fetched
	CoordinationURL string          // absolute URL the coordination client appends its operations to
	TicketHeader    string
	Ticket          string
	TLSPin          string
}

// Session is a started engine and its coordination.
type Session interface {
	// Path returns the engine's path class to the host now: "direct", "relayed" or "none". It never waits.
	Path() string
	// Do sends a request over the direct path; req's URL names the saved origin.
	Do(req *http.Request) (*http.Response, error)
	Close()
}

// Launcher starts an engine and its coordination client.
type Launcher interface {
	Launch(ctx context.Context, c LaunchConfig) (Session, error)
}

// Config is what a run needs.
type Config struct {
	Request       Request
	Script        []Op
	StateDir      string
	ForcedRegular bool
	API           *API
	// Launcher starts the engine in cold mode.
	Launcher Launcher
	// NewFacade makes the facade in play mode.
	NewFacade func(key []byte, req Request) (Facade, error)
	// TicketHeader names the header that carries the enrollment ticket.
	TicketHeader string
	// NodeKeyString returns the public node key of a private key, as enrollment takes it.
	NodeKeyString func(key []byte) string
}

// finish turns a run's error into the record's last fields.
func finish(rec *recorder, err error) Record {
	out := rec.snapshot()
	out.Complete = err == nil
	if err != nil {
		out.Error = redact.Error(err)
	}
	return out
}

// sleepUntil waits until at seconds after start, or until ctx ends.
func sleepUntil(ctx context.Context, start time.Time, at float64) error {
	d := time.Until(start.Add(time.Duration(at * float64(time.Second))))
	if d <= 0 {
		return ctx.Err()
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// resolveMedia turns a plan's stream URL into the request URL on the saved origin.
func resolveMedia(origin, raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return nil, errors.New("the stream URL is not a URL")
	}
	base, _ := url.Parse(origin)
	if u.IsAbs() && (u.Scheme != base.Scheme || u.Host != base.Host) {
		return nil, errors.New("the stream URL is not on the saved origin")
	}
	if !u.IsAbs() && !strings.HasPrefix(raw, "/") {
		return nil, errors.New("the stream URL is neither absolute nor a path")
	}
	u.Scheme, u.Host, u.User, u.Fragment = base.Scheme, base.Host, nil, ""
	return u, nil
}

// engineHandle is an engine that starts beside the API calls.
type engineHandle struct {
	once sync.Once
	done chan struct{}
	sess Session
	err  error
}

func newEngineHandle() *engineHandle { return &engineHandle{done: make(chan struct{})} }

// start launches once; calls after the first do nothing.
func (h *engineHandle) start(f func() (Session, error)) {
	h.once.Do(func() {
		go func() {
			h.sess, h.err = f()
			close(h.done)
		}()
	})
}

// ready returns the session when the launch has finished and worked, without waiting.
func (h *engineHandle) ready() (sess Session, done bool, err error) {
	select {
	case <-h.done:
		return h.sess, true, h.err
	default:
		return nil, false, nil
	}
}

// closeWait is how long close waits for a launch that has not finished.
const closeWait = 5 * time.Second

// close ends the engine once its launch has finished, waiting up to closeWait for
// one that is still running. A launch that never started leaves nothing to close.
func (h *engineHandle) close() {
	h.once.Do(func() { close(h.done) })
	select {
	case <-h.done:
		if h.sess != nil {
			h.sess.Close()
		}
	case <-time.After(closeWait):
	}
}

// RunCold runs the script in cold-start mode: the engine and coordination start
// beside the first API call, advice is read once at encode with no wait, and the
// first media GET goes over the direct path or HTTPS. It imports no facade.
func RunCold(ctx context.Context, c Config) Record {
	rec := newRecorder(time.Now())
	return finish(rec, runCold(ctx, c, rec))
}

func runCold(ctx context.Context, c Config, rec *recorder) error {
	key, st, err := openState(c.StateDir)
	if err != nil {
		return err
	}
	capDoc, err := c.API.Capability(ctx)
	if err != nil {
		return err
	}
	var head struct {
		State           string `json:"state"`
		CoordinationURL string `json:"coordination_url"`
	}
	if json.Unmarshal(capDoc, &head) != nil || head.State != "available" {
		return errors.New("direct connections are not available: the capability state is not available")
	}
	path := c.Request.ConnectionPath
	if !st.usable(path, time.Now()) {
		e, err := c.API.Enroll(ctx, c.NodeKeyString(key), path)
		if err != nil {
			return err
		}
		st = stored{Enrollment: e, ConnectionPath: path}
		if err := saveEnrollment(c.StateDir, st); err != nil {
			return err
		}
	}
	coord := st.CoordinationURL
	if coord == "" {
		coord = head.CoordinationURL
	}
	if !strings.HasPrefix(coord, "/") || strings.HasPrefix(coord, "//") || strings.ContainsAny(coord, "?#") {
		return errors.New("the coordination URL is not a path on the API origin")
	}
	sess := session{attemptID: uuid(), profileID: c.Request.Header("X-Profile-Id")}
	if sess.installationID, err = c.API.Installation(ctx); err != nil {
		return err
	}
	launch := func() (Session, error) {
		return c.Launcher.Launch(ctx, LaunchConfig{
			Key: key, Capability: capDoc, CoordinationURL: c.Request.Origin + coord, TicketHeader: c.TicketHeader, Ticket: st.Ticket, TLSPin: c.Request.TLSPin,
		})
	}

	// t0: the clock of every at_ms and at_s starts here.
	t0 := time.Now()
	rec.restart(t0)
	engine := newEngineHandle()
	defer engine.close()
	for _, op := range c.Script {
		if err := sleepUntil(ctx, t0, op.AtS); err != nil {
			return errors.New("the run was cancelled")
		}
		switch op.Op {
		case "wait":
		case "stop":
			return nil
		case "hold_engine":
			engine.start(launch)
		case "detail":
			engine.start(launch)
			if sess.fileID, err = c.API.WatchFileID(ctx, c.Request.ItemID); err != nil {
				return err
			}
		case "play":
			engine.start(launch)
			if sess.fileID == "" {
				if sess.fileID, err = c.API.WatchFileID(ctx, c.Request.ItemID); err != nil {
					return err
				}
			}
			if err := coldPlay(ctx, c, rec, engine, sess); err != nil {
				return err
			}
		}
	}
	return nil
}

// coldPlay reads advice with no wait, posts the start and fetches the first media URL.
func coldPlay(ctx context.Context, c Config, rec *recorder, engine *engineHandle, sess session) error {
	live, done, lerr := engine.ready()
	pathClass := "none"
	switch {
	case !done:
	case lerr != nil:
		rec.action("engine_start_failed", redact.Error(lerr))
	default:
		pathClass = live.Path()
	}
	advice := "regular"
	if pathClass == "direct" && !c.ForcedRegular {
		advice = "direct"
	}
	rec.advice(advice, pathClass)
	dec, err := c.API.Start(ctx, sess, advice, 0)
	if err != nil {
		return err
	}
	plan, err := readPlan(dec.PlaybackPlan)
	if err != nil {
		return err
	}
	executor := "app"
	if plan.Transport == "direct" {
		executor = "engine"
	}
	rec.plan("start", plan.Transport, executor, c.ForcedRegular)
	u, err := resolveMedia(c.Request.Origin, plan.StreamURL)
	if err != nil {
		return err
	}
	if plan.Transport == "direct" && live == nil {
		return errors.New("the plan is direct but the engine is not running")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return errors.New("build the media request")
	}
	req.Header = c.API.MediaHeaders(plan)
	var res *http.Response
	route := "regular"
	if plan.Transport == "direct" {
		route = "direct"
		res, err = live.Do(req)
	} else {
		res, err = c.API.http.Do(req)
	}
	if err != nil {
		return fmt.Errorf("first media GET: %s", redact.Transport(err))
	}
	defer res.Body.Close()
	rec.with(func(r *Record) { r.FirstMedia = &FirstMedia{AtMS: rec.ms(), Status: res.StatusCode, Route: route} })
	n, _ := io.Copy(io.Discard, io.LimitReader(res.Body, mediaReadLimit))
	rec.bytes(route == "direct", n)
	if route == "regular" {
		rec.protocol(res.Proto)
	}
	if res.StatusCode < 200 || res.StatusCode > 299 {
		return fmt.Errorf("first media GET: HTTP %d", res.StatusCode)
	}
	return nil
}
