package conformance

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/Silo-Server/silo-direct/internal/redact"
)

// Silo's routes the driver calls, as docs/direct-connections-api.md and
// docs/playback-api.md name them.
const (
	capabilityPath   = "/api/v2/capabilities/direct-connections"
	enrollmentPath   = "/api/v2/direct-connections/enrollment"
	installationPath = "/api/v2/playback/capabilities"
	startPath        = "/api/v2/playback/start"
	deviceHeader     = "X-Silo-Device-Id"
	deviceID         = "conformance"
	maxBody          = 1 << 20
)

// Problem is a non-2xx answer: its status and the final segment of its problem type.
type Problem struct {
	Status int
	Code   string
}

func (p *Problem) Error() string { return fmt.Sprintf("HTTP %d %s", p.Status, p.Code) }

// API calls Silo's native API with the request's headers. No error it returns
// holds a header value or a URL query.
type API struct {
	origin  string
	headers map[string]string
	// http carries regular reads: HTTP/1.1 only when the run forces it. h1 always does.
	http, h1 *http.Client
	// loopback carries reads of the gateway's loopback URLs.
	loopback *http.Client
}

// NewAPI returns an API client for req. tlsConf is nil for plain http origins and
// the pinned configuration for https. http11 pins the client to HTTP/1.1, as the
// forced-regular control needs; otherwise https may use HTTP/2.
func NewAPI(req Request, tlsConf *tls.Config, http11 bool) *API {
	client := func(h1 bool) *http.Client {
		// Each client gets its own copy: the HTTP/2 transport rewrites NextProtos in the config it is given, which would make the
		// HTTP/1.1 client offer h2.
		tr := &http.Transport{TLSClientConfig: tlsConf.Clone(), MaxIdleConnsPerHost: 4, IdleConnTimeout: 30 * time.Second, ForceAttemptHTTP2: !h1}
		if h1 {
			tr.TLSNextProto = map[string]func(string, *tls.Conn) http.RoundTripper{}
		}
		return &http.Client{Transport: tr, CheckRedirect: refuseRedirect}
	}
	a := &API{origin: req.Origin, headers: req.Headers, h1: client(true), loopback: &http.Client{CheckRedirect: refuseRedirect}}
	a.http = a.h1
	if !http11 {
		a.http = client(false)
	}
	return a
}

// MediaHeaders returns the request headers plus the plan's own, for a media request.
func (a *API) MediaHeaders(info planInfo) http.Header {
	h := a.Headers()
	for k, v := range info.Headers {
		h.Set(k, v)
	}
	return h
}

// Close drops the client's idle connections.
func (a *API) Close() {
	a.http.CloseIdleConnections()
	a.h1.CloseIdleConnections()
	a.loopback.CloseIdleConnections()
}

func refuseRedirect(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

// Headers returns a copy of the request headers, with the one device ID every request carries: Silo selects the device's Direct state
// by it, so a start without it plans regular.
func (a *API) Headers() http.Header {
	h := http.Header{}
	for k, v := range a.headers {
		h.Set(k, v)
	}
	h.Set(deviceHeader, deviceID)
	return h
}

func (a *API) do(ctx context.Context, method, path string, extra http.Header, body any, out any) error {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return errors.New("encode request body")
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, a.origin+path, rd)
	if err != nil {
		return errors.New("build request")
	}
	req.Header = a.Headers()
	for k, v := range extra {
		req.Header[k] = v
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := a.http.Do(req)
	if err != nil {
		return fmt.Errorf("%s %s: %s", method, path, redact.Transport(err))
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(res.Body, maxBody))
	if err != nil {
		return fmt.Errorf("%s %s: read body: %s", method, path, redact.Transport(err))
	}
	if res.StatusCode < 200 || res.StatusCode > 299 {
		var p struct {
			Type string `json:"type"`
		}
		_ = json.Unmarshal(raw, &p)
		code := p.Type
		if i := strings.LastIndex(code, "/"); i >= 0 {
			code = code[i+1:]
		}
		return &Problem{Status: res.StatusCode, Code: redact.String(code)}
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("%s %s: the answer is not the expected JSON", method, path)
	}
	return nil
}

// Capability returns the direct-connections capability document, as the facade takes it.
func (a *API) Capability(ctx context.Context) (json.RawMessage, error) {
	var doc json.RawMessage
	return doc, a.do(ctx, http.MethodGet, capabilityPath, nil, nil, &doc)
}

// Enrollment is the ticket the server gave this device.
type Enrollment struct {
	Ticket          string    `json:"ticket"`
	ExpiresAt       time.Time `json:"expires_at"`
	CoordinationURL string    `json:"coordination_url"`
}

// Enroll enrolls the device with nodeKey and the connection path.
func (a *API) Enroll(ctx context.Context, nodeKey, connectionPath string) (Enrollment, error) {
	var e Enrollment
	body := map[string]string{"node_key": nodeKey, "connection_path": connectionPath}
	err := a.do(ctx, http.MethodPost, enrollmentPath, nil, body, &e)
	if err == nil && e.Ticket == "" {
		err = errors.New("enroll: the answer holds no ticket")
	}
	return e, err
}

// WatchFileID returns the first version's file ID of an item's watch detail.
func (a *API) WatchFileID(ctx context.Context, itemID string) (string, error) {
	var d struct {
		Versions []struct {
			FileID json.Number `json:"file_id"`
		} `json:"versions"`
	}
	if err := a.do(ctx, http.MethodGet, "/api/v2/watch/"+itemID, nil, nil, &d); err != nil {
		return "", err
	}
	if len(d.Versions) == 0 || d.Versions[0].FileID.String() == "" {
		return "", errors.New("the watch detail lists no version")
	}
	return d.Versions[0].FileID.String(), nil
}

// session holds what a start or replan body repeats.
type session struct {
	installationID string
	profileID      string
	attemptID      string
	fileID         string
}

// Installation reads the installation ID the start body names.
func (a *API) Installation(ctx context.Context) (string, error) {
	var c struct {
		InstallationID string `json:"installation_id"`
	}
	if err := a.do(ctx, http.MethodGet, installationPath, nil, nil, &c); err != nil {
		return "", err
	}
	if c.InstallationID == "" {
		return "", errors.New("the playback capabilities hold no installation_id")
	}
	return c.InstallationID, nil
}

// uuid returns a random version 4 UUID.
func uuid() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:])
}

// capabilities returns the codec claim and the playback context every start and
// replan carries: H.264, AAC, MP4, original bytes over HTTP.
func capabilities() (map[string]any, map[string]any) {
	delivery := map[string]any{
		"enabled": true, "supported_on_device": true, "containers": []string{"mp4"}, "video_codecs": []string{"h264"},
		"audio_decode_codecs": []string{"aac"}, "audio_passthrough_codecs": []string{},
		"subtitles": map[string]any{"embedded_text": false, "sidecar_text": false, "ass_styling": false, "embedded_bitmap": false, "sidecar_bitmap": false, "font_attachments": false},
		"features":  []string{}, "validated_claims": []string{}, "transformations": []string{}, "auth_header_refresh": false,
	}
	caps := map[string]any{
		"video_evidence": "declared", "audio_evidence": "declared", "codecs_video": []string{"h264"}, "codecs_video_hardware": []string{},
		"codecs_audio": []string{"aac"}, "containers": []string{"mp4"}, "hdr": false,
	}
	playback := map[string]any{
		"protocol_version": 3, "form_factor": "desktop", "app_version": "conformance", "device": map[string]any{"platform": "linux"},
		"output": map[string]any{}, "deliveries": map[string]any{"original_http": delivery},
	}
	return caps, playback
}

// Decision is the part of a start or replan answer the driver reads.
type Decision struct {
	Outcome      string          `json:"outcome"`
	SessionID    string          `json:"session_id"`
	PlaybackPlan json.RawMessage `json:"playback_plan"`
}

// Start posts a playback start with the given media transport.
func (a *API) Start(ctx context.Context, s session, transport string, startS float64) (Decision, error) {
	caps, pctx := capabilities()
	body := map[string]any{
		"installation_id": s.installationID, "protocol_version": 3, "client_features": []string{"playback_plan_v3"}, "file_id": s.fileID,
		"profile_id": s.profileID, "playback_attempt_id": s.attemptID, "quality_preference": "auto", "allow_alternate_versions": false,
		"subtitle_fidelity_preference": "compatible", "start_position": startS, "media_transport": transport,
		"client_capabilities": caps, "client_playback_context": pctx,
	}
	var d Decision
	if err := a.do(ctx, http.MethodPost, startPath, nil, body, &d); err != nil {
		return d, err
	}
	return d, decisionError(d)
}

// Replan posts a failure-recovery replan of plan onto the given media transport.
func (a *API) Replan(ctx context.Context, s session, plan planInfo, transport string, positionS float64) (Decision, error) {
	caps, pctx := capabilities()
	body := map[string]any{
		"installation_id": s.installationID, "protocol_version": 3, "client_features": []string{"playback_plan_v3"}, "operation": "failure_recovery",
		"playback_attempt_id": s.attemptID, "replan_request_id": uuid(), "failed_plan_id": plan.ID, "plan_attempt_id": plan.ID,
		"plan_attempt_key": plan.AttemptKey, "attempted_plan_keys": []string{plan.AttemptKey}, "attempt_count": 1, "quality_preference": "auto",
		"position_seconds": positionS, "media_transport": transport, "selected_tracks": map[string]any{},
		"failure":             map[string]any{"classification": "network"},
		"client_capabilities": caps, "client_playback_context": pctx,
	}
	var d Decision
	if err := a.do(ctx, http.MethodPost, "/api/v2/playback/"+plan.SessionID+"/replan", nil, body, &d); err != nil {
		return d, err
	}
	return d, decisionError(d)
}

func decisionError(d Decision) error {
	if d.Outcome != "playable" || len(d.PlaybackPlan) == 0 {
		return fmt.Errorf("playback is not playable: outcome %q", redact.String(d.Outcome))
	}
	return nil
}

// planInfo is what a plan names for a replan, a bitrate and a media URL.
type planInfo struct {
	ID         string
	AttemptKey string
	SessionID  string
	Transport  string
	BitrateKbp int64
	StreamURL  string
	// Headers are the plan's media request headers; a value never reaches output.
	Headers map[string]string
}

// readPlan reads the fields of a plan the driver uses.
func readPlan(raw json.RawMessage) (planInfo, error) {
	var p struct {
		PlanID         string `json:"plan_id"`
		AttemptKey     string `json:"plan_attempt_key"`
		SessionID      string `json:"session_id"`
		MediaTransport string `json:"media_transport"`
		Recipe         struct {
			Bitrate int64 `json:"bitrate_kbps"`
		} `json:"effective_recipe"`
		Stream struct {
			URL     string            `json:"url"`
			Headers map[string]string `json:"headers"`
		} `json:"stream"`
	}
	if err := json.Unmarshal(raw, &p); err != nil || p.PlanID == "" || p.SessionID == "" || p.Stream.URL == "" {
		return planInfo{}, errors.New("the plan lacks plan_id, session_id or stream.url")
	}
	return planInfo{p.PlanID, p.AttemptKey, p.SessionID, p.MediaTransport, p.Recipe.Bitrate, p.Stream.URL, p.Stream.Headers}, nil
}
