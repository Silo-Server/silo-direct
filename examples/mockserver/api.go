package main

import (
	"bytes"
	"crypto/rand"
	"crypto/subtle"
	"embed"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"path"
	"strings"
	"time"

	"github.com/darthShadow/shunpike/coordination/protocol"
)

// media holds the one media file the server plays (media/gen.sh makes sample.mp4) and its HLS cut (media/gen-hls.sh makes hls/).
//
//go:embed media/sample.mp4 media/hls
var media embed.FS

var sample = mustRead("media/sample.mp4")

func mustRead(name string) []byte {
	b, err := media.ReadFile(name)
	if err != nil {
		panic(err)
	}
	return b
}

// api answers the routes a plan uses, with the shapes Silo's contract gives them: the direct-connections capability document,
// the enrollment route, the playback start route that returns a playback plan, a health route, and the progressive media route.
type api struct {
	token string
	item  string
	host  *host
	pin   string
	port  int
	lab   *lab // nil outside -lab
}

func (a *api) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v2/health", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})
	mux.HandleFunc("GET /api/v2/capabilities/direct-connections", a.auth(a.capability))
	mux.HandleFunc("POST /api/v2/direct-connections/enrollment", a.auth(a.enrollment))
	mux.HandleFunc("POST /api/v2/playback/start", a.auth(a.start))
	// A plan's stream URL is relative to the API root (/stream/<session>); the wrapper's gateway asks for the same media under
	// /api/v2, and an app on the regular path asks for it wherever it resolves the plan URL, so both spellings answer.
	mux.HandleFunc("GET /api/v2/stream/{session}", a.auth(a.stream))
	mux.HandleFunc("GET /stream/{session}", a.auth(a.stream))
	// The HLS item's playlists and segments: the master, then the one-segment-deep directory the gateway scopes. Both spellings
	// answer, as for progressive media.
	for _, prefix := range []string{"/api/v2", ""} {
		mux.HandleFunc("GET "+prefix+"/playback/transcode/{session}/master.m3u8", a.auth(a.hls("master.m3u8")))
		mux.HandleFunc("GET "+prefix+"/playback/transcode/{session}/segment/{name}", a.auth(a.hls("")))
	}
	if a.lab != nil {
		mux.HandleFunc("GET /mock/seen", a.auth(a.lab.seen))
		mux.HandleFunc("POST /mock/mode", a.auth(a.lab.setMode))
	}
	mux.Handle("/coordination/", http.StripPrefix("/coordination", a.host.coordination()))
	return mux
}

// auth checks the bearer token, which both the API and the media routes require, as Silo's do.
func (a *api) auth(next http.HandlerFunc) http.HandlerFunc {
	want := []byte("Bearer " + a.token)
	return func(w http.ResponseWriter, r *http.Request) {
		if subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), want) != 1 {
			problem(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		next(w, r)
	}
}

func (a *api) capability(w http.ResponseWriter, _ *http.Request) {
	node, err := a.host.nodeKey()
	if err != nil {
		problem(w, http.StatusInternalServerError, "node_key")
		return
	}
	no := false
	writeJSON(w, http.StatusOK, map[string]any{
		"state":             "available",
		"allowed":           true,
		"protocol_revision": protocol.Revision,
		"coordination_url":  "/coordination",
		"tls_pin":           a.pin,
		"stun_servers":      []string{},
		"ack_decimation":    &no,
		"quiet_idle":        false,
		"hosts":             []map[string]string{{"host_id": "api", "node_key": node, "state": "available"}},
	})
}

func (a *api) enrollment(w http.ResponseWriter, r *http.Request) {
	var body struct {
		NodeKey        string `json:"node_key"`
		ConnectionPath string `json:"connection_path"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&body); err != nil {
		problem(w, http.StatusBadRequest, "invalid_request")
		return
	}
	var key protocol.NodeKey
	if err := key.UnmarshalText([]byte(body.NodeKey)); err != nil || key.IsZero() {
		problem(w, http.StatusBadRequest, "invalid_node_key")
		return
	}
	device := r.Header.Get("X-Silo-Device-Id")
	if device == "" {
		problem(w, http.StatusBadRequest, "no_device")
		return
	}
	expires := time.Now().Add(time.Hour)
	ticket, err := a.host.enroll(r.Context(), device, key, expires)
	if err != nil {
		problem(w, http.StatusServiceUnavailable, "enrollment_failed")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ticket": ticket, "expires_at": expires.UTC().Format(time.RFC3339)})
}

// start answers a playback start with a V3 plan for the one item: the original file over progressive HTTP, or for the item's
// "-hls" twin the same media as HLS, on the media transport the app asked for.
func (a *api) start(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ItemID         string `json:"item_id"`
		MediaTransport string `json:"media_transport"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&body); err != nil || (body.ItemID != a.item && body.ItemID != a.item+"-hls") {
		problem(w, http.StatusNotFound, "item_not_found")
		return
	}
	if body.MediaTransport != "direct" && body.MediaTransport != "regular" {
		problem(w, http.StatusBadRequest, "invalid_media_transport")
		return
	}
	id := newSession()
	delivery := "original_http"
	stream := map[string]any{
		"url":            "/stream/" + id,
		"protocol":       "http_progressive",
		"container":      "mp4",
		"mime_type":      "video/mp4",
		"headers":        map[string]any{},
		"header_refresh": "none",
	}
	if body.ItemID == a.item+"-hls" {
		delivery = "server_transcode_hls"
		stream = map[string]any{
			"url":            "/playback/transcode/" + id + "/master.m3u8",
			"protocol":       "hls",
			"container":      "hls",
			"mime_type":      "application/vnd.apple.mpegurl",
			"headers":        map[string]any{},
			"header_refresh": "none",
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"protocol_version": 3,
		"outcome":          "playable",
		"session_id":       id,
		"playback_plan": map[string]any{
			"protocol_version": 3,
			"plan_id":          "plan:" + id,
			"session_id":       id,
			"media_transport":  body.MediaTransport,
			"expires_at":       time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
			"delivery":         delivery,
			"stream":           stream,
			"effective_recipe": map[string]any{"video_codec": "h264", "audio_codec": "aac", "width": 320, "height": 240, "bitrate_kbps": 200},
		},
	})
}

// hls serves the HLS item's files: the master playlist when name is set, else the file the route names (the media playlist or a
// segment, one path segment under segment/).
func (a *api) hls(name string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		file := name
		if file == "" {
			file = r.PathValue("name")
		}
		// The name is one path segment of a fixed set: the embedded folder answers for nothing else.
		if file != path.Base(file) || strings.HasPrefix(file, ".") {
			problem(w, http.StatusNotFound, "not_found")
			return
		}
		data, err := media.ReadFile("media/hls/" + file)
		if err != nil {
			problem(w, http.StatusNotFound, "not_found")
			return
		}
		if strings.HasSuffix(file, ".m3u8") {
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		} else {
			w.Header().Set("Content-Type", "video/mp2t")
		}
		http.ServeContent(w, r, file, time.Time{}, bytes.NewReader(data))
	}
}

// stream serves the media file with range support, so any player can start and seek.
func (a *api) stream(w http.ResponseWriter, r *http.Request) {
	http.ServeContent(w, r, "sample.mp4", time.Time{}, bytes.NewReader(sample))
}

func newSession() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// problem writes an error as an RFC 9457 problem, whose type's last path segment is the code the example reads.
func problem(w http.ResponseWriter, status int, code string) {
	w.Header().Set("Content-Type", "application/problem+json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"type": "https://example.invalid/problems/" + code, "title": code, "status": status})
}
