package conformance

import (
	"encoding/json"
	"io"
	"sync"
	"sync/atomic"
	"time"
)

// PlanEvent is one plan the run opened.
type PlanEvent struct {
	AtMS           int64  `json:"at_ms"`
	Operation      string `json:"operation"`
	MediaTransport string `json:"media_transport"`
	Executor       string `json:"executor"`
	RequireHTTP11  bool   `json:"require_http11"`
}

// AdviceEvent is the advice read as one start or replan was posted.
type AdviceEvent struct {
	AtMS   int64  `json:"at_ms"`
	Advice string `json:"advice"`
	Path   string `json:"path"`
}

// FirstMedia is the first media GET of a cold run.
type FirstMedia struct {
	AtMS   int64  `json:"at_ms"`
	Status int    `json:"status"`
	Route  string `json:"route"`
}

// ActionEvent is one facade action the run handled.
type ActionEvent struct {
	AtMS   int64  `json:"at_ms"`
	Type   string `json:"type"`
	Reason string `json:"reason"`
}

// Stall is one stretch of an empty buffer.
type Stall struct {
	AtMS int64 `json:"at_ms"`
	MS   int64 `json:"ms"`
}

// Resource is one subtitle or font file the resources op read: its kind (subtitle or font), the path that carried it (direct for a gateway
// plan, regular otherwise), the HTTP status (0 when no response came) and the bytes read.
type Resource struct {
	Kind      string `json:"kind"`
	Transport string `json:"transport"`
	Status    int    `json:"status"`
	Bytes     int64  `json:"bytes"`
}

// Record is the one JSON object the driver prints.
type Record struct {
	Complete         bool            `json:"complete"`
	Error            string          `json:"error"`
	Plans            []PlanEvent     `json:"plans"`
	AdviceAtPost     []AdviceEvent   `json:"advice_at_post"`
	FirstMedia       *FirstMedia     `json:"first_media,omitempty"`
	Actions          []ActionEvent   `json:"actions"`
	StartupS         float64         `json:"startup_s"`
	SeekS            float64         `json:"seek_s"`
	StallTotalS      float64         `json:"stall_total_s"`
	Stalls           []Stall         `json:"stalls"`
	RegularProtocols []string        `json:"regular_protocols"`
	BytesDirect      int64           `json:"bytes_direct"`
	BytesRegular     int64           `json:"bytes_regular"` // the regular playback's bytes
	StatusFinal      json.RawMessage `json:"status_final,omitempty"`
	Resources        []Resource      `json:"resources"`

	// T0UnixNS is the wall-clock instant, in Unix nanoseconds, that every at_ms in the record counts from. A reader that compares the record's
	// times with another clock's (the scenario's) shifts by the difference of the two starts.
	T0UnixNS int64 `json:"t0_unix_ns"`
}

// recorder collects a Record from the goroutines of one run and stamps events with
// the milliseconds since the run began.
type recorder struct {
	mu sync.Mutex
	// startNS is the run's start, in Unix nanoseconds; restart moves it, and ms reads it from any goroutine.
	startNS atomic.Int64
	rec     Record
}

func newRecorder(start time.Time) *recorder {
	r := &recorder{rec: Record{
		Plans: []PlanEvent{}, AdviceAtPost: []AdviceEvent{}, Actions: []ActionEvent{}, Stalls: []Stall{}, RegularProtocols: []string{}, Resources: []Resource{},
	}}
	r.restart(start)
	return r
}

// restart makes t the instant that every at_ms counts from, and records it as the record's t0_unix_ns.
func (r *recorder) restart(t time.Time) {
	r.startNS.Store(t.UnixNano())
	r.with(func(c *Record) { c.T0UnixNS = t.UnixNano() })
}

// ms returns the milliseconds from the run's start to now.
func (r *recorder) ms() int64 {
	return (time.Now().UnixNano() - r.startNS.Load()) / int64(time.Millisecond)
}

func (r *recorder) with(f func(*Record)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	f(&r.rec)
}

func (r *recorder) plan(operation, transport, executor string, http11 bool) {
	r.with(func(c *Record) {
		c.Plans = append(c.Plans, PlanEvent{r.ms(), operation, transport, executor, http11})
	})
}

func (r *recorder) advice(advice, path string) {
	r.with(func(c *Record) { c.AdviceAtPost = append(c.AdviceAtPost, AdviceEvent{r.ms(), advice, path}) })
}

func (r *recorder) action(typ, reason string) {
	r.with(func(c *Record) { c.Actions = append(c.Actions, ActionEvent{r.ms(), typ, reason}) })
}

// protocol notes the HTTP version a regular read used.
func (r *recorder) protocol(proto string) {
	r.with(func(c *Record) {
		for _, p := range c.RegularProtocols {
			if p == proto {
				return
			}
		}
		c.RegularProtocols = append(c.RegularProtocols, proto)
	})
}

func (r *recorder) bytes(direct bool, n int64) {
	r.with(func(c *Record) {
		if direct {
			c.BytesDirect += n
		} else {
			c.BytesRegular += n
		}
	})
}

func (r *recorder) resource(kind, transport string, status int, n int64) {
	r.with(func(c *Record) { c.Resources = append(c.Resources, Resource{kind, transport, status, n}) })
}

// snapshot returns a copy of the record.
func (r *recorder) snapshot() Record {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.rec
}

// Print writes the record as one JSON object and a newline.
func Print(w io.Writer, rec Record) error {
	b, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	_, err = w.Write(append(b, '\n'))
	return err
}
