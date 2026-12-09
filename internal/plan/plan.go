// Package plan turns a Silo V3 playback plan into a route of the device core.
//
// Silo knowledge lives here and nowhere in the core: which plan fields carry media
// URLs, which gateway rule each URL kind gets, and when a plan cannot run on the
// direct path. A Direct plan's media URLs are rewritten to the loopback URLs the
// core returns; a regular plan passes through unchanged after the core records its
// need.
package plan

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/url"
	"path"
	"reflect"
	"strings"

	"github.com/darthShadow/shunpike/device"
)

// Executors say who plays the plan the caller gets back.
const (
	// ExecutorGateway means the media URLs are loopback URLs served by the core.
	ExecutorGateway = "gateway"
	// ExecutorApp means the plan is the server's plan unchanged: the app plays it
	// on its own stack.
	ExecutorApp = "app"
)

// Core is the part of the device core that Open uses.
type Core interface {
	OpenRoute(device.Route) ([]string, error)
	Abandon(id, reason string)
}

// Opened is a plan that Open accepted.
type Opened struct {
	PlanID    string
	SessionID string
	Executor  string
	// Plan is the plan JSON the app plays: rewritten for the gateway, else the input.
	Plan json.RawMessage
}

// subtitleExtra are the query parameters a subtitle request may add to the
// projected URL (Silo's internal/playback/subtitle_stream.go:40-52).
var subtitleExtra = []string{"windowed", "position", "duration"}

// paced are the deliveries the server paces itself, so the slow-UDP rule skips them.
var paced = map[string]bool{"server_transcode_hls": true, "server_remux_hls": true, "server_remux_progressive": true}

// Open parses raw, the playback_plan object as the server sent it, and opens its
// route. base is the saved base URL. A Direct plan that cannot run on the gateway
// is abandoned in the core and returns device.ErrNotRunnable; input that is not a
// V3 plan returns device.ErrInvalid. No error text holds a URL or a query.
func Open(c Core, base *url.URL, raw []byte) (Opened, error) {
	m, err := decode(raw)
	if err != nil {
		return Opened{}, err
	}
	planID, sessionID := str(m, "plan_id"), str(m, "session_id")
	if planID == "" || sessionID == "" {
		return Opened{}, invalid("the plan has no plan_id or session_id")
	}
	need := bitrate(m)
	out := Opened{PlanID: planID, SessionID: sessionID}
	switch str(m, "media_transport") {
	case "direct":
	case "", "regular":
		if _, err := c.OpenRoute(device.Route{ID: planID, NeedKbps: need, Regular: true}); err != nil {
			return Opened{}, err
		}
		out.Executor, out.Plan = ExecutorApp, bytes.Clone(raw)
		return out, nil
	default:
		return Opened{}, invalid("the plan's media_transport is not regular or direct")
	}

	proj, err := project(m, base)
	if err != nil {
		c.Abandon(planID, "no_path")
		return Opened{}, err
	}
	urls, err := c.OpenRoute(device.Route{ID: planID, NeedKbps: need, Paced: paced[str(m, "delivery")], Resources: proj.resources})
	if err != nil {
		return Opened{}, err
	}
	if len(urls) != len(proj.resources) {
		c.Abandon(planID, "no_path")
		return Opened{}, unrunnable("the core returned a different number of URLs than resources")
	}
	for _, s := range proj.slots {
		s.obj[s.key] = urls[s.resource] + s.query
	}
	b, err := marshal(m)
	if err != nil {
		c.Abandon(planID, "no_path")
		return Opened{}, invalid("the rewritten plan does not encode")
	}
	out.Executor, out.Plan = ExecutorGateway, b
	return out, nil
}

// decode reads raw as one JSON object, keeping numbers as written.
func decode(raw []byte) (map[string]any, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var m map[string]any
	if err := dec.Decode(&m); err != nil || m == nil {
		return nil, invalid("the plan is not a JSON object")
	}
	if dec.More() {
		return nil, invalid("the plan holds more than one JSON value")
	}
	return m, nil
}

func marshal(m map[string]any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(m); err != nil {
		return nil, err
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}

func invalid(detail string) error { return fmt.Errorf("%w: %s", device.ErrInvalid, detail) }

func unrunnable(detail string) error { return fmt.Errorf("%w: %s", device.ErrNotRunnable, detail) }

func obj(m map[string]any, key string) map[string]any {
	v, _ := m[key].(map[string]any)
	return v
}

func str(m map[string]any, key string) string {
	v, _ := m[key].(string)
	return v
}

// bitrate returns the plan's effective bitrate in kbps, or 0 when it has none.
func bitrate(m map[string]any) int64 {
	n, ok := obj(m, "effective_recipe")["bitrate_kbps"].(json.Number)
	if !ok {
		return 0
	}
	kbps, err := n.Int64()
	if err != nil || kbps < 0 {
		return 0
	}
	return kbps
}

// slot is one URL field to rewrite once the core returns its loopback URL.
type slot struct {
	obj      map[string]any
	key      string
	resource int    // index of the resource whose URL replaces the field
	query    string // "?" and the original query when the resource does not carry it
}

type projection struct {
	resources []device.Resource
	slots     []slot
}

func (p *projection) add(o map[string]any, key string, r device.Resource, query string) {
	p.slots = append(p.slots, slot{obj: o, key: key, resource: len(p.resources), query: query})
	p.resources = append(p.resources, r)
}

// covers reports whether the field o[key] is one a slot rewrites.
func (p *projection) covers(o map[string]any, key string) bool {
	for _, s := range p.slots {
		if s.key == key && reflect.ValueOf(s.obj).Pointer() == reflect.ValueOf(o).Pointer() {
			return true
		}
	}
	return false
}

// project builds the resources of a Direct plan and the fields they rewrite, and
// refuses a plan whose media it cannot cover.
func project(m map[string]any, base *url.URL) (projection, error) {
	var p projection
	b := newBase(base)

	stream := obj(m, "stream")
	if stream == nil {
		return p, unrunnable("the plan has no stream")
	}
	l, err := b.logical(str(stream, "url"))
	if err != nil {
		return p, err
	}
	query := ""
	if l.query != "" {
		query = "?" + l.query
	}
	switch {
	case isProgressive(l.path):
		p.add(stream, "url", device.Resource{Path: l.path, Query: device.QueryAny}, query)
	case isHLSMaster(l.path):
		p.add(stream, "url", device.Resource{Path: l.path, Query: device.QueryAny}, query)
		p.resources = append(p.resources, device.Resource{Path: segmentDir(l.path), Child: true, Query: device.QueryAny})
	default:
		return p, unrunnable("the stream URL is not a progressive or HLS media route")
	}
	delete(stream, "parallel_range_url")

	sub := obj(m, "subtitle")
	if inv, ok := sub["inventory"].([]any); ok {
		for _, it := range inv {
			item, ok := it.(map[string]any)
			if !ok {
				return p, unrunnable("a subtitle inventory entry is not an object")
			}
			if err := b.subtitle(&p, item, "url"); err != nil {
				return p, err
			}
			if err := b.font(&p, item, "font_bundle_url"); err != nil {
				return p, err
			}
		}
	}
	if art := obj(sub, "artifact"); art != nil {
		if err := b.subtitle(&p, art, "url"); err != nil {
			return p, err
		}
	}

	if hit := b.firstUnrewrittenMedia(m, &p); hit != "" {
		return p, unrunnable("the plan holds a media URL in the field " + hit + ", which the wrapper does not carry")
	}
	return p, nil
}

// subtitle adds the resource of a sidecar subtitle URL held in o[key]; an absent
// or empty URL adds none.
func (b base) subtitle(p *projection, o map[string]any, key string) error {
	raw := str(o, key)
	if raw == "" {
		return nil
	}
	l, err := b.logical(raw)
	if err != nil {
		return err
	}
	if !isSubtitle(l.path) {
		return unrunnable("a subtitle URL is not a subtitle media route")
	}
	p.add(o, key, device.Resource{Path: l.path, RawQuery: l.query, Query: device.QueryIdentity, Extra: subtitleExtra}, "")
	return nil
}

// font adds the resource of a font bundle URL held in o[key].
func (b base) font(p *projection, o map[string]any, key string) error {
	raw := str(o, key)
	if raw == "" {
		return nil
	}
	l, err := b.logical(raw)
	if err != nil {
		return err
	}
	if !isFonts(l.path) {
		return unrunnable("a font bundle URL is not a font media route")
	}
	p.add(o, key, device.Resource{Path: l.path, RawQuery: l.query, Query: device.QueryExact}, "")
	return nil
}

// base is the saved base URL's scheme, host and path.
type base struct {
	scheme, host, path string
}

func newBase(u *url.URL) base {
	return base{scheme: u.Scheme, host: strings.ToLower(u.Host), path: strings.TrimRight(u.Path, "/")}
}

// logicalURL is a media URL as the core sees it: the path at the API host and the
// query, with the saved base path and the /api/v2 spelling settled.
type logicalURL struct {
	path  string // always starts with /api/v2/
	query string
}

// logical resolves a plan URL against the base. A relative URL is relative to the
// API root; an absolute one must name the base's origin and, when the base has a
// path, start with it, which is stripped once. A URL in the plan's v1 spelling
// (/stream/..., /playback/transcode/...) gains the /api/v2 prefix. Anything else
// cannot be carried and refuses the plan.
func (b base) logical(raw string) (logicalURL, error) {
	if raw == "" {
		return logicalURL{}, unrunnable("a media URL is empty")
	}
	u, err := url.Parse(raw)
	if err != nil || u.User != nil || u.Fragment != "" || u.Opaque != "" || u.RawPath != "" {
		return logicalURL{}, unrunnable("a media URL is not a plain URL")
	}
	p := u.Path
	switch {
	case u.IsAbs():
		if u.Scheme != b.scheme || strings.ToLower(u.Host) != b.host {
			return logicalURL{}, unrunnable("a media URL is off the saved base origin")
		}
		if b.path != "" {
			rest, ok := strings.CutPrefix(p, b.path)
			if !ok || !strings.HasPrefix(rest, "/") {
				return logicalURL{}, unrunnable("a media URL is outside the saved base path")
			}
			p = rest
		}
	case u.Host != "" || !strings.HasPrefix(p, "/"):
		return logicalURL{}, unrunnable("a media URL is not an absolute path")
	}
	switch {
	case strings.HasPrefix(p, "/api/v2/"):
	case strings.HasPrefix(p, "/stream/"), strings.HasPrefix(p, "/playback/transcode/"):
		p = "/api/v2" + p
	default:
		return logicalURL{}, unrunnable("a media URL is not under a media route")
	}
	if path.Clean(p) != p {
		return logicalURL{}, unrunnable("a media URL path is not canonical")
	}
	return logicalURL{path: p, query: u.RawQuery}, nil
}

// segments returns the path segments below prefix, or false when p is not under
// it or holds an empty segment.
func segments(p, prefix string) ([]string, bool) {
	rest, ok := strings.CutPrefix(p, prefix)
	if !ok || rest == "" {
		return nil, false
	}
	parts := strings.Split(rest, "/")
	for _, s := range parts {
		if s == "" {
			return nil, false
		}
	}
	return parts, true
}

// isProgressive matches /api/v2/stream/<session>.
func isProgressive(p string) bool {
	s, ok := segments(p, "/api/v2/stream/")
	return ok && len(s) == 1
}

// isHLSMaster matches /api/v2/playback/transcode/<session>/master.m3u8.
func isHLSMaster(p string) bool {
	s, ok := segments(p, "/api/v2/playback/transcode/")
	return ok && len(s) == 2 && s[1] == "master.m3u8"
}

// segmentDir returns /api/v2/playback/transcode/<session>/segment for a master path.
func segmentDir(master string) string {
	return strings.TrimSuffix(master, "master.m3u8") + "segment"
}

// isSubtitle matches /api/v2/stream/<session>/subtitles/<track>.
func isSubtitle(p string) bool {
	s, ok := segments(p, "/api/v2/stream/")
	return ok && len(s) == 3 && s[1] == "subtitles"
}

// isFonts matches /api/v2/stream/<session>/subtitles/<n>/fonts.
func isFonts(p string) bool {
	s, ok := segments(p, "/api/v2/stream/")
	return ok && len(s) == 4 && s[1] == "subtitles" && s[3] == "fonts"
}

// firstUnrewrittenMedia walks every string of the plan and returns the name of the
// first one that reads as a media URL and that no slot rewrites, or "".
// header_refresh_url is an API call and stays as it is.
func (b base) firstUnrewrittenMedia(m map[string]any, p *projection) string {
	hit := ""
	var walk func(parent map[string]any, name string, v any)
	walk = func(parent map[string]any, name string, v any) {
		if hit != "" {
			return
		}
		switch t := v.(type) {
		case string:
			if name != "header_refresh_url" && b.readsAsMedia(t) && (parent == nil || !p.covers(parent, name)) {
				hit = name
			}
		case map[string]any:
			for k, c := range t {
				walk(t, k, c)
			}
		case []any:
			for _, c := range t {
				walk(nil, name, c)
			}
		}
	}
	walk(nil, "plan", m)
	return hit
}

// readsAsMedia reports whether s names a media route of the API host: a path under
// /stream/ or /playback/, in the v1 or v2 spelling, relative or on the base origin.
func (b base) readsAsMedia(s string) bool {
	if !strings.HasPrefix(s, "/") && !strings.HasPrefix(s, "http://") && !strings.HasPrefix(s, "https://") {
		return false
	}
	u, err := url.Parse(s)
	if err != nil {
		return false
	}
	p := u.Path
	if u.IsAbs() {
		if strings.ToLower(u.Host) != b.host {
			return false
		}
		p = strings.TrimPrefix(p, b.path)
	}
	for _, prefix := range []string{"/api/v2", "/api/v1"} {
		if rest, ok := strings.CutPrefix(p, prefix); ok {
			p = rest
			break
		}
	}
	return strings.HasPrefix(p, "/stream/") || strings.HasPrefix(p, "/playback/")
}
