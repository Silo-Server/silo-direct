package plan

import (
	"encoding/json"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/darthShadow/shunpike/device"
)

const (
	session = "11111111-1111-4111-8111-111111111111"
	token   = "0123456789abcdef0123456789abcdef"
	loop    = "http://127.0.0.1:41234/d/" + token
)

var extra = []string{"windowed", "position", "duration"}

// fakeCore records the routes Open asks for and answers loopback URLs as the
// gateway does: the resource's path, then its query when the resource carries one.
type fakeCore struct {
	routes    []device.Route
	abandoned [][2]string
	err       error
}

func (f *fakeCore) OpenRoute(r device.Route) ([]string, error) {
	f.routes = append(f.routes, r)
	if f.err != nil {
		return nil, f.err
	}
	if r.Regular {
		return nil, nil
	}
	urls := make([]string, len(r.Resources))
	for i, res := range r.Resources {
		urls[i] = loop + res.Path
		if res.RawQuery != "" {
			urls[i] += "?" + res.RawQuery
		}
	}
	return urls, nil
}

func (f *fakeCore) Abandon(id, reason string) {
	f.abandoned = append(f.abandoned, [2]string{id, reason})
}

func mustURL(t *testing.T, s string) *url.URL {
	t.Helper()
	u, err := url.Parse(s)
	if err != nil {
		t.Fatal(err)
	}
	return u
}

// planOf reads a recorded decision and returns its playback_plan as a Direct plan,
// after edit changes it.
func planOf(t *testing.T, fixture string, edit func(p map[string]any)) []byte {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "testdata", "protocol_v3", fixture))
	if err != nil {
		t.Fatal(err)
	}
	var d struct {
		PlaybackPlan map[string]any `json:"playback_plan"`
	}
	if err := json.Unmarshal(raw, &d); err != nil || d.PlaybackPlan == nil {
		t.Fatalf("%s holds no playback_plan: %v", fixture, err)
	}
	d.PlaybackPlan["media_transport"] = "direct"
	if edit != nil {
		edit(d.PlaybackPlan)
	}
	b, err := json.Marshal(d.PlaybackPlan)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func stream(rest string) string { return "/api/v2/stream/" + session + rest }

func sub(file, query string) device.Resource {
	return device.Resource{Path: stream("/subtitles/" + file), RawQuery: query, Query: device.QueryIdentity, Extra: extra}
}

func font(n, query string) device.Resource {
	return device.Resource{Path: stream("/subtitles/" + n + "/fonts"), RawQuery: query, Query: device.QueryExact}
}

const externalKey = "file_id=42&external_subtitle_key=f903db1c5624c46c4a2c20f2fd8cd247fc0d46e6471c91d4ddb651ae4e039448"

func TestProgressiveFixturesBuildTheirResources(t *testing.T) {
	progressive := device.Resource{Path: stream(""), Query: device.QueryAny}
	cases := []struct {
		fixture string
		want    []device.Resource
	}{
		{"decision_response.json", []device.Resource{
			progressive,
			sub("0.vtt", externalKey),
			sub("1.ass", "file_id=42&embedded_stream_index=0"),
			font("1", "file_id=42&embedded_stream_index=0"),
			sub("2.sup", "file_id=42&embedded_stream_index=1"),
			sub("4.vtt", "file_id=42"),
		}},
		{"direct-decision_response.json", []device.Resource{
			progressive,
			sub("0.vtt", externalKey),
			sub("1.vtt", "file_id=42&embedded_stream_index=3"),
		}},
		{"native-decision_response.json", []device.Resource{
			progressive,
			sub("0.vtt", externalKey),
			sub("1.vtt", "file_id=42&embedded_stream_index=3"),
		}},
	}
	for _, c := range cases {
		fc := &fakeCore{}
		got, err := Open(fc, mustURL(t, "https://example.com"), planOf(t, c.fixture, nil))
		if err != nil {
			t.Errorf("%s: Open: %v", c.fixture, err)
			continue
		}
		if len(fc.routes) != 1 {
			t.Errorf("%s: %d routes opened, want 1", c.fixture, len(fc.routes))
			continue
		}
		if !reflect.DeepEqual(fc.routes[0].Resources, c.want) {
			t.Errorf("%s: the resources built are %+v, want %+v", c.fixture, fc.routes[0].Resources, c.want)
		}
		if got.Executor != ExecutorGateway {
			t.Errorf("%s: executor %q, want gateway", c.fixture, got.Executor)
		}
		var out struct {
			Stream struct {
				URL string `json:"url"`
			} `json:"stream"`
		}
		if err := json.Unmarshal(got.Plan, &out); err != nil || out.Stream.URL != loop+stream("") {
			t.Errorf("%s: stream.url is %q, want %q (%v)", c.fixture, out.Stream.URL, loop+stream(""), err)
		}
	}
}

func TestEverySubtitleAndFontURLIsRewrittenToItsLoopbackURL(t *testing.T) {
	fc := &fakeCore{}
	got, err := Open(fc, mustURL(t, "https://example.com"), planOf(t, "decision_response.json", nil))
	if err != nil {
		t.Fatal(err)
	}
	var out struct {
		Subtitle struct {
			Inventory []struct {
				URL  string `json:"url"`
				Font string `json:"font_bundle_url"`
			} `json:"inventory"`
		} `json:"subtitle"`
	}
	if err := json.Unmarshal(got.Plan, &out); err != nil {
		t.Fatal(err)
	}
	want := map[int][2]string{
		0: {loop + stream("/subtitles/0.vtt") + "?" + externalKey, ""},
		1: {loop + stream("/subtitles/1.ass") + "?file_id=42&embedded_stream_index=0", loop + stream("/subtitles/1/fonts") + "?file_id=42&embedded_stream_index=0"},
		2: {loop + stream("/subtitles/2.sup") + "?file_id=42&embedded_stream_index=1", ""},
		3: {"", ""},
		4: {loop + stream("/subtitles/4.vtt") + "?file_id=42", ""},
	}
	if len(out.Subtitle.Inventory) != len(want) {
		t.Fatalf("%d inventory entries, want %d", len(out.Subtitle.Inventory), len(want))
	}
	for i, w := range want {
		item := out.Subtitle.Inventory[i]
		if item.URL != w[0] || item.Font != w[1] {
			t.Errorf("inventory %d: url %q font %q, want url %q font %q", i, item.URL, item.Font, w[0], w[1])
		}
	}
}

func TestTheSelectedSubtitleArtifactIsRewrittenToo(t *testing.T) {
	fc := &fakeCore{}
	artifact := "/stream/" + session + "/subtitles/1.vtt?file_id=42&embedded_stream_index=3"
	raw := planOf(t, "direct-decision_response.json", func(p map[string]any) {
		p["subtitle"].(map[string]any)["artifact"] = map[string]any{"url": artifact, "mime_type": "text/vtt", "format": "vtt", "timing_origin_seconds": 0}
	})
	got, err := Open(fc, mustURL(t, "https://example.com"), raw)
	if err != nil {
		t.Fatalf("a plan with a selected sidecar subtitle must open: %v", err)
	}
	var out struct {
		Subtitle struct {
			Artifact struct {
				URL string `json:"url"`
			} `json:"artifact"`
		} `json:"subtitle"`
	}
	if err := json.Unmarshal(got.Plan, &out); err != nil {
		t.Fatal(err)
	}
	want := loop + stream("/subtitles/1.vtt") + "?file_id=42&embedded_stream_index=3"
	if out.Subtitle.Artifact.URL != want {
		t.Errorf("artifact url is %q, want %q", out.Subtitle.Artifact.URL, want)
	}
}

func TestHLSPlansBuildTheMasterAndSegmentResources(t *testing.T) {
	hlsPath := "/api/v2/playback/transcode/" + session
	master := device.Resource{Path: hlsPath + "/master.m3u8", Query: device.QueryAny}
	segment := device.Resource{Path: hlsPath + "/segment", Child: true, Query: device.QueryAny}
	for _, fixture := range []string{"hls-subtitle-rendition-decision_response.json", "hls-subtitle-renditions-all-decision_response.json", "learned-limit-decision_response.json"} {
		fc := &fakeCore{}
		got, err := Open(fc, mustURL(t, "https://example.com"), planOf(t, fixture, nil))
		if err != nil {
			t.Errorf("%s: Open: %v", fixture, err)
			continue
		}
		var hls []device.Resource
		for _, r := range fc.routes[0].Resources {
			if strings.HasPrefix(r.Path, "/api/v2/playback/transcode/") {
				hls = append(hls, r)
			}
		}
		if !reflect.DeepEqual(hls, []device.Resource{master, segment}) {
			t.Errorf("%s: the HLS resources are %+v, want the master and the segment directory only", fixture, hls)
		}
		var out struct {
			Stream struct {
				URL string `json:"url"`
			} `json:"stream"`
		}
		if err := json.Unmarshal(got.Plan, &out); err != nil || out.Stream.URL != loop+master.Path {
			t.Errorf("%s: stream.url is %q, want %q (%v)", fixture, out.Stream.URL, loop+master.Path, err)
		}
	}
}

// matches reports whether resource r covers request path p, as device.Resource
// documents it: the exact path, or with Child one more path segment below it.
func matches(r device.Resource, p string) bool {
	if !r.Child {
		return p == r.Path
	}
	rest, ok := strings.CutPrefix(p, r.Path+"/")
	return ok && rest != "" && !strings.Contains(rest, "/")
}

func coveredBy(rs []device.Resource, p string) bool {
	for _, r := range rs {
		if matches(r, p) {
			return true
		}
	}
	return false
}

func TestSiblingSessionsAndTheConnectionReadMatchNoResource(t *testing.T) {
	const other = "22222222-2222-4222-8222-222222222222"
	fcP, fcH := &fakeCore{}, &fakeCore{}
	if _, err := Open(fcP, mustURL(t, "https://example.com"), planOf(t, "decision_response.json", nil)); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(fcH, mustURL(t, "https://example.com"), planOf(t, "learned-limit-decision_response.json", nil)); err != nil {
		t.Fatal(err)
	}
	progressive, hls := fcP.routes[0].Resources, fcH.routes[0].Resources
	hlsPath := "/api/v2/playback/transcode/"
	for _, p := range []string{
		"/api/v2/stream/" + other,
		"/api/v2/stream/" + other + "/subtitles/0.vtt",
		"/api/v2/playback/connection",
		"/api/v2/playback/bandwidth-probe",
		"/api/v2/stream/" + session + "/subtitles",
		"/api/v2/stream/" + session + "/other",
	} {
		if coveredBy(progressive, p) || coveredBy(hls, p) {
			t.Errorf("%s is covered by a resource built for session %s", p, session)
		}
	}
	for _, p := range []string{
		hlsPath + other + "/master.m3u8",
		hlsPath + other + "/segment/seg-1.ts",
		hlsPath + session + "/segment/a/b",
		hlsPath + session + "/segment",
		hlsPath + session + "/segment/",
		"/api/v2/stream/" + session,
	} {
		if coveredBy(hls, p) {
			t.Errorf("%s is covered by a resource built for the HLS plan of session %s", p, session)
		}
	}
	if !coveredBy(hls, hlsPath+session+"/segment/seg-1.ts") || !coveredBy(hls, hlsPath+session+"/master.m3u8") || !coveredBy(progressive, "/api/v2/stream/"+session) {
		t.Error("a path the plan needs is not covered by its resources")
	}
}

func TestParallelRangeURLIsRemovedAndHeaderRefreshStays(t *testing.T) {
	fc := &fakeCore{}
	refresh := "/api/v2/playback/sessions/" + session + "/headers"
	raw := planOf(t, "decision_response.json", func(p map[string]any) {
		s := p["stream"].(map[string]any)
		s["parallel_range_url"] = "https://media.example.net/stream/" + session
		s["header_refresh_url"] = refresh
	})
	got, err := Open(fc, mustURL(t, "https://example.com"), raw)
	if err != nil {
		t.Fatal(err)
	}
	var out struct {
		Stream map[string]any `json:"stream"`
	}
	if err := json.Unmarshal(got.Plan, &out); err != nil {
		t.Fatal(err)
	}
	if _, present := out.Stream["parallel_range_url"]; present {
		t.Errorf("parallel_range_url is still in the plan: %v", out.Stream["parallel_range_url"])
	}
	if out.Stream["header_refresh_url"] != refresh {
		t.Errorf("header_refresh_url is %v, want it unchanged", out.Stream["header_refresh_url"])
	}
}

func TestUnknownMediaStringRejectsThePlan(t *testing.T) {
	cases := map[string]func(p map[string]any){
		"a v1 media URL in an unknown field": func(p map[string]any) { p["mirror_url"] = "/stream/" + session + "/other" },
		"a v2 transcode URL in a nested map": func(p map[string]any) {
			p["stream"].(map[string]any)["backup"] = map[string]any{"u": "/api/v2/playback/transcode/" + session + "/x"}
		},
		"an absolute media URL in a list": func(p map[string]any) { p["alternates"] = []any{"https://example.com/api/v2/stream/" + session} },
		"a second font URL the plan lists too": func(p map[string]any) {
			p["subtitle"].(map[string]any)["fonts"] = []any{"/stream/" + session + "/subtitles/9/fonts?file_id=42"}
		},
	}
	for name, edit := range cases {
		fc := &fakeCore{}
		_, err := Open(fc, mustURL(t, "https://example.com"), planOf(t, "decision_response.json", edit))
		if !errors.Is(err, device.ErrNotRunnable) {
			t.Errorf("%s: error %v, want plan_not_runnable", name, err)
		}
		if len(fc.routes) != 0 {
			t.Errorf("%s: a route was opened for a plan that must be rejected", name)
		}
		if len(fc.abandoned) != 1 || fc.abandoned[0][1] != "no_path" {
			t.Errorf("%s: abandoned = %v, want the plan abandoned once", name, fc.abandoned)
		}
	}
}

func TestMediaOffTheBaseOriginOrOffTheMediaRoutesRejectsThePlan(t *testing.T) {
	cases := map[string]string{
		"another origin":               "https://cdn.example.net/api/v2/stream/" + session,
		"another scheme":               "http://example.com/api/v2/stream/" + session,
		"a network-path reference":     "//cdn.example.net/api/v2/stream/" + session,
		"a v1 route":                   "/api/v1/stream/" + session,
		"a route that is not media":    "/api/v2/playback/connection",
		"a dot segment":                "/api/v2/stream/" + session + "/../other",
		"an encoded slash":             "/api/v2/stream/" + session + "%2Fother",
		"a stream with a second level": "/api/v2/stream/" + session + "/extra",
		"a relative path":              "api/v2/stream/" + session,
		"an empty URL":                 "",
	}
	for name, u := range cases {
		fc := &fakeCore{}
		_, err := Open(fc, mustURL(t, "https://example.com"), planOf(t, "decision_response.json", func(p map[string]any) {
			p["stream"].(map[string]any)["url"] = u
		}))
		if !errors.Is(err, device.ErrNotRunnable) || len(fc.routes) != 0 {
			t.Errorf("%s: error %v with %d routes opened, want plan_not_runnable and none", name, err, len(fc.routes))
		}
	}
}

func TestBasePathIsStrippedOnce(t *testing.T) {
	base := mustURL(t, "https://example.com/silo")
	cases := []struct {
		name, streamURL string
		ok              bool
	}{
		{"a relative URL is already at the API root", "/api/v2/stream/" + session, true},
		{"an absolute URL under the base path", "https://example.com/silo/api/v2/stream/" + session, true},
		{"the base path twice", "https://example.com/silo/silo/api/v2/stream/" + session, false},
		{"an absolute URL outside the base path", "https://example.com/api/v2/stream/" + session, false},
	}
	for _, c := range cases {
		fc := &fakeCore{}
		_, err := Open(fc, base, planOf(t, "decision_response.json", func(p map[string]any) {
			p["stream"].(map[string]any)["url"] = c.streamURL
		}))
		switch {
		case c.ok && err != nil:
			t.Errorf("%s: %v", c.name, err)
		case c.ok && fc.routes[0].Resources[0].Path != stream(""):
			t.Errorf("%s: path %q, want %q with the base path gone", c.name, fc.routes[0].Resources[0].Path, stream(""))
		case !c.ok && !errors.Is(err, device.ErrNotRunnable):
			t.Errorf("%s: error %v, want plan_not_runnable", c.name, err)
		}
	}
}

func TestQueryOnTheStreamURLTravelsOnTheLoopbackURL(t *testing.T) {
	fc := &fakeCore{}
	got, err := Open(fc, mustURL(t, "https://example.com"), planOf(t, "decision_response.json", func(p map[string]any) {
		p["stream"].(map[string]any)["url"] = "/stream/" + session + "?st=TOKEN&x=1"
	}))
	if err != nil {
		t.Fatal(err)
	}
	if r := fc.routes[0].Resources[0]; r.RawQuery != "" || r.Query != device.QueryAny {
		t.Errorf("the stream resource is %+v, want any query and none recorded", r)
	}
	var out struct {
		Stream struct {
			URL string `json:"url"`
		} `json:"stream"`
	}
	if err := json.Unmarshal(got.Plan, &out); err != nil {
		t.Fatal(err)
	}
	if want := loop + stream("") + "?st=TOKEN&x=1"; out.Stream.URL != want {
		t.Errorf("stream.url is %q, want %q", out.Stream.URL, want)
	}
}

func TestRegularPlanOpensARegularRouteAndPassesThrough(t *testing.T) {
	fc := &fakeCore{}
	raw, err := os.ReadFile(filepath.Join("..", "..", "testdata", "protocol_v3", "native-decision_response.json"))
	if err != nil {
		t.Fatal(err)
	}
	var d struct {
		PlaybackPlan json.RawMessage `json:"playback_plan"`
	}
	if err := json.Unmarshal(raw, &d); err != nil {
		t.Fatal(err)
	}
	got, err := Open(fc, mustURL(t, "https://example.com"), d.PlaybackPlan)
	if err != nil {
		t.Fatal(err)
	}
	want := device.Route{ID: "plan:a680c35d1e3530c72145adb0d10eab2e", NeedKbps: 8000, Regular: true}
	if len(fc.routes) != 1 || !reflect.DeepEqual(fc.routes[0], want) {
		t.Errorf("routes opened = %+v, want one %+v", fc.routes, want)
	}
	if got.Executor != ExecutorApp || string(got.Plan) != string(d.PlaybackPlan) {
		t.Errorf("a regular plan must come back unchanged with executor app; executor %q, plan changed %v", got.Executor, string(got.Plan) != string(d.PlaybackPlan))
	}
}

func TestNeedAndPacingComeFromThePlan(t *testing.T) {
	cases := []struct {
		fixture string
		need    int64
		paced   bool
	}{
		{"decision_response.json", 8000, false},
		{"learned-limit-decision_response.json", 3608, true},
		{"hls-subtitle-rendition-decision_response.json", 2000, true},
	}
	for _, c := range cases {
		fc := &fakeCore{}
		if _, err := Open(fc, mustURL(t, "https://example.com"), planOf(t, c.fixture, nil)); err != nil {
			t.Errorf("%s: %v", c.fixture, err)
			continue
		}
		if r := fc.routes[0]; r.NeedKbps != c.need || r.Paced != c.paced {
			t.Errorf("%s: need %d paced %v, want need %d paced %v", c.fixture, r.NeedKbps, r.Paced, c.need, c.paced)
		}
	}
}

func TestInputThatIsNoPlanIsInvalid(t *testing.T) {
	read := func(name string) []byte {
		b, err := os.ReadFile(filepath.Join("..", "..", "testdata", "protocol_v3", name))
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	cases := map[string][]byte{
		"an error response":          read("error_response.json"),
		"a capability response":      read("capability_response.json"),
		"text":                       []byte("not json"),
		"an array":                   []byte("[]"),
		"two values":                 []byte(`{"plan_id":"p","session_id":"s"}{}`),
		"a plan with no session":     []byte(`{"plan_id":"p"}`),
		"an unknown media_transport": []byte(`{"plan_id":"p","session_id":"s","media_transport":"relay"}`),
	}
	for name, raw := range cases {
		fc := &fakeCore{}
		if _, err := Open(fc, mustURL(t, "https://example.com"), raw); !errors.Is(err, device.ErrInvalid) {
			t.Errorf("%s: error %v, want invalid_argument", name, err)
		}
		if len(fc.routes) != 0 {
			t.Errorf("%s: opened a route", name)
		}
	}
}

func TestACoreRefusalPassesThroughWithoutAbandon(t *testing.T) {
	fc := &fakeCore{err: device.ErrNotRunnable}
	_, err := Open(fc, mustURL(t, "https://example.com"), planOf(t, "decision_response.json", nil))
	if !errors.Is(err, device.ErrNotRunnable) {
		t.Errorf("error %v, want the core's plan_not_runnable", err)
	}
	if len(fc.abandoned) != 0 {
		t.Errorf("abandoned = %v, want none: the core already raised the route's action", fc.abandoned)
	}
}

func TestNoErrorTextHoldsAQueryOrAToken(t *testing.T) {
	secret := "SECRETTOKEN"
	cases := map[string]func(p map[string]any){
		"off origin": func(p map[string]any) {
			p["stream"].(map[string]any)["url"] = "https://cdn.example.net/api/v2/stream/x?st=" + secret
		},
		"unknown string": func(p map[string]any) { p["mirror"] = "/stream/" + session + "/o?st=" + secret },
		"bad route":      func(p map[string]any) { p["stream"].(map[string]any)["url"] = "/api/v2/other?st=" + secret },
	}
	for name, edit := range cases {
		_, err := Open(&fakeCore{}, mustURL(t, "https://example.com"), planOf(t, "decision_response.json", edit))
		if err == nil || strings.Contains(err.Error(), secret) || strings.Contains(err.Error(), "?") {
			t.Errorf("%s: error %q must exist and hold no query or token", name, err)
		}
	}
}
