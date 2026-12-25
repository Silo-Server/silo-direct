package main

import (
	"bytes"
	"crypto/rand"
	"crypto/subtle"
	"embed"
	"encoding/hex"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"path"
	"slices"
	"strconv"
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

// api answers the routes an example uses, with the shapes Silo's contract gives them: the server's identity and the account,
// the direct-connections capability document, the enrollment route, the playback capabilities and watch detail that name what
// a start sends, the playback start route that returns a playback plan, and the media routes.
type api struct {
	token   string
	profile string
	item    string
	host    *host
	pin     string
	port    int
	lab     *lab // nil outside -lab
}

func (a *api) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v2/system/identity", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"server_id": "mock"})
	})
	// Silo asks for the token on the account route and not for the profile.
	mux.HandleFunc("GET /api/v2/account/me", a.auth(func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"id": accountID})
	}))
	mux.HandleFunc("GET /api/v2/capabilities/direct-connections", a.viewer(a.capability))
	mux.HandleFunc("POST /api/v2/direct-connections/enrollment", a.viewer(a.enrollment))
	mux.HandleFunc("GET /api/v2/playback/capabilities", a.viewer(a.playbackCapabilities))
	mux.HandleFunc("GET /api/v2/watch/{id}", a.viewer(a.watch))
	mux.HandleFunc("POST /api/v2/playback/start", a.viewer(a.start))
	// Silo asks for the token on a media request and not for the profile.
	mux.HandleFunc("GET /api/v2/stream/{session}", a.auth(a.stream))
	// The HLS item's playlists and segments: the master, then the one-segment-deep directory the gateway scopes.
	mux.HandleFunc("GET /api/v2/playback/transcode/{session}/master.m3u8", a.auth(a.hls("master.m3u8")))
	mux.HandleFunc("GET /api/v2/playback/transcode/{session}/segment/{name}", a.auth(a.hls("")))
	if a.lab != nil {
		mux.HandleFunc("GET /mock/seen", a.auth(a.lab.seen))
		mux.HandleFunc("POST /mock/mode", a.auth(a.lab.setMode))
		// The speed check signs in with the enrollment ticket, not the bearer token.
		mux.HandleFunc("GET "+speedTestPath+"/", a.lab.speedCheck)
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

// viewer is auth plus X-Profile-Id, which Silo requires on the profile-scoped routes an app calls (on the watch detail while a
// profile of the account is limited). The trust lab (-lab) asks for none: the library's live checks name no profile.
func (a *api) viewer(next http.HandlerFunc) http.HandlerFunc {
	return a.auth(func(w http.ResponseWriter, r *http.Request) {
		if a.lab == nil {
			switch r.Header.Get("X-Profile-Id") {
			case a.profile:
			case "":
				problem(w, http.StatusUnprocessableEntity, "validation_failed")
				return
			default:
				problem(w, http.StatusNotFound, "not_found")
				return
			}
		}
		next(w, r)
	})
}

// accountID names the one account.
const accountID = "1"

// installationID names this server's playback installation. A start repeats it.
const installationID = "5f0c2b7e-3d1a-4c8b-9e6f-2a4d8b1c7e90"

func (a *api) playbackCapabilities(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"state": "available", "allowed": true, "installation_id": installationID, "protocol_versions": []int{3}})
}

// titles are the items the server plays. The file ID of a title is its position here, counted from 1.
func (a *api) titles() []string { return []string{a.item, a.item + "-hls", a.item + "-slow"} }

func (a *api) watch(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	file := slices.Index(a.titles(), id) + 1
	if file == 0 {
		problem(w, http.StatusNotFound, "not_found")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"content_id": id, "type": "movie", "title": "Example", "versions": []map[string]string{{"file_id": strconv.Itoa(file)}}, "subtitles": []any{}})
}

func (a *api) capability(w http.ResponseWriter, _ *http.Request) {
	node, err := a.host.nodeKey()
	if err != nil {
		problem(w, http.StatusInternalServerError, "node_key")
		return
	}
	no := false
	doc := map[string]any{
		"state":             "available",
		"allowed":           true,
		"protocol_revision": protocol.Revision,
		"coordination_url":  "/coordination",
		"tls_pin":           a.pin,
		"stun_servers":      []string{},
		"ack_decimation":    &no,
		"hosts":             []map[string]string{{"host_id": "api", "node_key": node, "state": "available"}},
	}
	if a.lab != nil {
		doc["speed_test_url"] = speedTestPath
	}
	writeJSON(w, http.StatusOK, doc)
}

func (a *api) enrollment(w http.ResponseWriter, r *http.Request) {
	var body struct {
		NodeKey        string `json:"node_key"`
		ConnectionPath string `json:"connection_path"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&body); err != nil {
		problem(w, http.StatusBadRequest, "invalid_request")
		return
	}
	if body.ConnectionPath != "automatic" && body.ConnectionPath != "direct_only" {
		problem(w, http.StatusUnprocessableEntity, "validation_failed")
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
	// Silo writes this expiry with milliseconds, always three digits.
	writeJSON(w, http.StatusOK, map[string]any{"ticket": ticket, "expires_at": expires.UTC().Format("2006-01-02T15:04:05.000Z")})
}

// start answers a playback start with a V3 plan for the item: the original file over progressive HTTP, or for the item's
// "-hls" twin the same media as HLS, on the media transport the app asked for. The "-slow" twin is the progressive file, served
// far below the rate its plan says the video needs.
func (a *api) start(w http.ResponseWriter, r *http.Request) {
	read := a.wholeStart
	if a.lab != nil {
		read = a.labStart
	}
	item, transport, ok := read(w, r)
	if !ok {
		return
	}
	if transport != "direct" && transport != "regular" {
		problem(w, http.StatusBadRequest, "invalid_media_transport")
		return
	}
	id := newSession()
	kbps := 200
	if item == a.item+"-slow" {
		id, kbps = slowPrefix+id, 4000
	}
	delivery := "original_http"
	stream := map[string]any{
		"url":            "/api/v2/stream/" + id,
		"protocol":       "http_progressive",
		"container":      "mp4",
		"mime_type":      "video/mp4",
		"headers":        map[string]any{},
		"header_refresh": "none",
	}
	if item == a.item+"-hls" {
		delivery = "server_transcode_hls"
		stream = map[string]any{
			"url":            "/api/v2/playback/transcode/" + id + "/master.m3u8",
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
			"media_transport":  transport,
			// Silo writes a plan's expiry in whole seconds.
			"expires_at":       time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
			"delivery":         delivery,
			"stream":           stream,
			"effective_recipe": map[string]any{"video_codec": "h264", "audio_codec": "aac", "width": 320, "height": 240, "bitrate_kbps": kbps},
		},
	})
}

// labStart reads the short start of the library's live checks: the item and the media transport.
func (a *api) labStart(w http.ResponseWriter, r *http.Request) (item, transport string, ok bool) {
	var body struct {
		ItemID         string `json:"item_id"`
		MediaTransport string `json:"media_transport"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&body); err != nil || !slices.Contains(a.titles(), body.ItemID) {
		problem(w, http.StatusNotFound, "item_not_found")
		return "", "", false
	}
	return body.ItemID, body.MediaTransport, true
}

// startBody is a playback start as the examples send it. The server refuses any other field, as Silo refuses one it does not
// know; an example that starts to send another of Silo's fields adds it here.
type startBody struct {
	InstallationID             string          `json:"installation_id"`
	ProtocolVersion            int             `json:"protocol_version"`
	ClientFeatures             []string        `json:"client_features"`
	FileID                     string          `json:"file_id"`
	ProfileID                  string          `json:"profile_id"`
	PlaybackAttemptID          string          `json:"playback_attempt_id"`
	QualityPreference          string          `json:"quality_preference"`
	SubtitleFidelityPreference string          `json:"subtitle_fidelity_preference"`
	MediaTransport             string          `json:"media_transport"`
	ClientCapabilities         json.RawMessage `json:"client_capabilities"`
	ClientPlaybackContext      json.RawMessage `json:"client_playback_context"`
}

// wholeStart reads a start and holds it to what Silo requires: every required member, those of the two capability blocks
// included, this server's installation, the profile of the X-Profile-Id header and a file it has. A title whose delivery the
// player does not claim gets no plan.
func (a *api) wholeStart(w http.ResponseWriter, r *http.Request) (item, transport string, ok bool) {
	refuse := func(status int, code, why string) (string, string, bool) {
		log.Printf("mockserver: playback start refused: %s", why)
		problem(w, status, code)
		return "", "", false
	}
	invalid := func(why string) (string, string, bool) {
		return refuse(http.StatusUnprocessableEntity, "validation_failed", why)
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<16))
	if err != nil {
		return invalid("unreadable body")
	}
	var body startBody
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&body); err != nil {
		return invalid(err.Error())
	}
	if m := lacks(raw, "installation_id", "protocol_version", "client_features", "file_id", "profile_id", "playback_attempt_id",
		"quality_preference", "subtitle_fidelity_preference", "client_capabilities", "client_playback_context"); m != "" {
		return invalid("no " + m)
	}
	if m := lacks(body.ClientCapabilities, "video_evidence", "audio_evidence", "codecs_video", "codecs_video_hardware", "codecs_audio", "containers", "hdr"); m != "" {
		return invalid("no client_capabilities." + m)
	}
	if m := lacks(body.ClientPlaybackContext, "protocol_version", "form_factor", "app_version", "device", "output", "deliveries"); m != "" {
		return invalid("no client_playback_context." + m)
	}
	var context struct {
		ProtocolVersion int                        `json:"protocol_version"`
		Deliveries      map[string]json.RawMessage `json:"deliveries"`
	}
	if err := json.Unmarshal(body.ClientPlaybackContext, &context); err != nil {
		return invalid("client_playback_context: " + err.Error())
	}
	for class, delivery := range context.Deliveries {
		if m := lacks(delivery, "enabled", "supported_on_device", "containers", "video_codecs", "audio_decode_codecs",
			"audio_passthrough_codecs", "subtitles", "features", "auth_header_refresh", "validated_claims", "transformations"); m != "" {
			return invalid("no deliveries." + class + "." + m)
		}
		var members map[string]json.RawMessage
		_ = json.Unmarshal(delivery, &members)
		if m := lacks(members["subtitles"], "embedded_text", "sidecar_text", "ass_styling", "embedded_bitmap", "sidecar_bitmap", "font_attachments"); m != "" {
			return invalid("no deliveries." + class + ".subtitles." + m)
		}
	}
	switch {
	case body.ProtocolVersion != 3 || context.ProtocolVersion != 3:
		return invalid("protocol_version is not 3")
	case body.ProfileID != r.Header.Get("X-Profile-Id"):
		return invalid("profile_id is not the X-Profile-Id profile")
	case len(body.PlaybackAttemptID) < 8 || len(body.PlaybackAttemptID) > 128:
		return invalid("playback_attempt_id is not 8 to 128 bytes")
	case body.SubtitleFidelityPreference != "preserve" && body.SubtitleFidelityPreference != "compatible":
		return invalid("subtitle_fidelity_preference is not preserve or compatible")
	case body.InstallationID != installationID:
		return refuse(http.StatusConflict, "installation_changed", "another installation_id")
	}
	file, err := strconv.Atoi(body.FileID)
	if err != nil || file < 1 || file > len(a.titles()) {
		return refuse(http.StatusNotFound, "not_found", "unknown file_id")
	}
	item = a.titles()[file-1]
	class := "original_http"
	if item == a.item+"-hls" {
		class = "hls"
	}
	if _, claimed := context.Deliveries[class]; !claimed {
		log.Printf("mockserver: playback start has no plan: no %s delivery", class)
		writeJSON(w, http.StatusOK, map[string]any{"protocol_version": 3, "outcome": "adaptation_unavailable"})
		return "", "", false
	}
	return item, body.MediaTransport, true
}

// lacks returns the first of members that the JSON object raw does not hold, or "".
func lacks(raw json.RawMessage, members ...string) string {
	var object map[string]json.RawMessage
	_ = json.Unmarshal(raw, &object)
	for _, m := range members {
		if v, ok := object[m]; !ok || string(v) == "null" {
			return m
		}
	}
	return ""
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
	if strings.HasPrefix(r.PathValue("session"), slowPrefix) {
		w = slowWriter{w}
	}
	http.ServeContent(w, r, "sample.mp4", time.Time{}, bytes.NewReader(sample))
}

const (
	// speedTestPath is where a Silo server serves the speed check, under its origin.
	speedTestPath = "/api/v2/direct-connections/speed-test"
	// slowPrefix starts the session ID of a "-slow" item's plan.
	slowPrefix = "slow-"
)

// slowWriter sends about 20 KB/s, 160 kbit/s.
type slowWriter struct{ http.ResponseWriter }

func (w slowWriter) Write(p []byte) (int, error) {
	written := 0
	for len(p) > 0 {
		time.Sleep(100 * time.Millisecond)
		n, err := w.ResponseWriter.Write(p[:min(len(p), 2048)])
		written += n
		if err != nil {
			return written, err
		}
		if err := http.NewResponseController(w.ResponseWriter).Flush(); err != nil {
			return written, err
		}
		p = p[n:]
	}
	return written, nil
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
