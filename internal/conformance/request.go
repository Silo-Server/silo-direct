// Package conformance is the app double that roadtest's cells run: it enrolls a
// device, plays one item against a Silo server over the direct path or over
// HTTPS, and prints one JSON record of what happened. cmd/conformance is its
// command line. Nothing it prints holds a header value, a ticket, a token or a
// URL query.
package conformance

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
)

// Request is the --request file, written by the harness.
type Request struct {
	Origin         string            `json:"origin"`
	Headers        map[string]string `json:"headers"`
	TLSPin         string            `json:"tls_pin"`
	ItemID         string            `json:"item_id"`
	ConnectionPath string            `json:"connection_path"`
}

// Base returns the origin as a URL.
func (r Request) Base() *url.URL {
	u, _ := url.Parse(r.Origin)
	return u
}

// Header returns the value of the named request header, matched without case.
func (r Request) Header(name string) string {
	for k, v := range r.Headers {
		if strings.EqualFold(k, name) {
			return v
		}
	}
	return ""
}

// ParseRequest reads and checks a request file's bytes. An unknown field is an
// error, so a misspelled key does not pass for a default.
func ParseRequest(raw []byte) (Request, error) {
	var r Request
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&r); err != nil {
		return Request{}, errors.New("the request file is not the expected JSON object")
	}
	u, err := url.Parse(r.Origin)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || u.User != nil || u.Path != "" && u.Path != "/" || u.RawQuery != "" || u.Fragment != "" {
		return Request{}, errors.New("the request's origin is an http or https origin with no path, query or user information")
	}
	r.Origin = u.Scheme + "://" + u.Host
	if r.ItemID == "" {
		return Request{}, errors.New("the request names no item_id")
	}
	switch r.ConnectionPath {
	case "":
		r.ConnectionPath = "automatic"
	case "automatic", "direct_only":
	default:
		return Request{}, errors.New("connection_path is automatic or direct_only")
	}
	return r, nil
}

// Op is one step of the script.
type Op struct {
	Op  string  `json:"op"`
	AtS float64 `json:"at_s"`
	ToS float64 `json:"to_s"`
}

// ParseScript reads and checks a script file's bytes: ops in time order, a play
// before any seek, and a stop or the end of the script last.
func ParseScript(raw []byte, mode string) ([]Op, error) {
	var ops []Op
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&ops); err != nil {
		return nil, errors.New("the script is not a JSON array of ops")
	}
	playing, last := false, 0.0
	for i, o := range ops {
		switch o.Op {
		case "detail", "wait", "stop", "hold_engine":
		case "play":
			playing = true
		case "seek":
			if !playing {
				return nil, fmt.Errorf("op %d: a seek comes after a play", i)
			}
			if o.ToS < 0 {
				return nil, fmt.Errorf("op %d: to_s is not negative", i)
			}
		default:
			return nil, fmt.Errorf("op %d: unknown op %q", i, o.Op)
		}
		if mode == "cold" && o.Op == "seek" {
			return nil, fmt.Errorf("op %d: cold mode has no seek", i)
		}
		if o.AtS < 0 || o.AtS < last {
			return nil, fmt.Errorf("op %d: at_s is not before the op before it", i)
		}
		last = o.AtS
	}
	return ops, nil
}
