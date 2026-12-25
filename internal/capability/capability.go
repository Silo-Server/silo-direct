// Package capability reads Silo's direct-connections capability document into the
// device core's Host. It is the one place that knows the document's shape and rule 1
// of Silo's client contract (docs/direct-connections-api.md, "Client Contract").
package capability

import (
	"encoding/json"
	"fmt"
	"net/url"
	"strings"

	"github.com/darthShadow/shunpike/coordination/protocol"
	"github.com/darthShadow/shunpike/device"
)

// maxDocument bounds the document the parser reads.
const maxDocument = 1 << 20

// apiHostID is the host_id of the one host the document lists.
const apiHostID = "api"

// stopOn are the coordination statuses that end coordination until the next
// capability: 409 capability_disabled (the toggle went off).
var stopOn = []int{409}

type document struct {
	State            string   `json:"state"`
	Allowed          *bool    `json:"allowed"`
	ProtocolRevision string   `json:"protocol_revision"`
	CoordinationURL  string   `json:"coordination_url"`
	TLSPin           string   `json:"tls_pin"`
	STUNServers      []string `json:"stun_servers"`
	ACKDecimation    *bool    `json:"ack_decimation"`
	ReceiveWindowMiB *int     `json:"receive_window_mib"`
	SpeedTestURL     string   `json:"speed_test_url"`
	Hosts            []struct {
		HostID  string `json:"host_id"`
		NodeKey string `json:"node_key"`
		State   string `json:"state"`
	} `json:"hosts"`
}

// Parse applies rule 1 to doc, the capability document as fetched, for the server
// at the saved base URL base. A document that says Direct is not usable here (not
// available, not allowed, the API host not available, a protocol revision this
// wrapper does not know, or a base URL that is not https) gives the zero Host and a
// nil error. A document that cannot be read, or that says available but holds an
// unusable value, gives the zero Host and an error wrapping device.ErrInvalid.
func Parse(doc []byte, base *url.URL) (device.Host, error) {
	if len(doc) > maxDocument {
		return device.Host{}, invalid("the capability document is too large")
	}
	var d document
	if err := json.Unmarshal(doc, &d); err != nil {
		return device.Host{}, invalid("the capability document is not the expected JSON")
	}
	if d.State != "available" || d.Allowed == nil || !*d.Allowed || d.ProtocolRevision != protocol.Revision || base.Scheme != "https" {
		return device.Host{}, nil
	}
	var node string
	found := false
	for _, h := range d.Hosts {
		if h.HostID == apiHostID && h.State == "available" {
			node, found = h.NodeKey, true
			break
		}
	}
	if !found {
		return device.Host{}, nil
	}
	var key protocol.NodeKey
	if err := key.UnmarshalText([]byte(node)); err != nil || key.IsZero() {
		return device.Host{}, invalid("the API host's node key is not a node key")
	}
	coord, err := resolve(base, d.CoordinationURL)
	if err != nil {
		return device.Host{}, err
	}
	h := device.Host{
		Available:       true,
		Origin:          base.Scheme + "://" + base.Host,
		CoordinationURL: coord,
		NodeKey:         key,
		TLSPin:          d.TLSPin,
		STUNServers:     d.STUNServers,
		ACKDecimation:   d.ACKDecimation,
		StopOn:          append([]int(nil), stopOn...),
	}
	if d.ReceiveWindowMiB != nil {
		h.ReceiveWindowMiB = *d.ReceiveWindowMiB
	}
	// A server without a speed test names no URL, and the host is usable without one.
	if d.SpeedTestURL != "" {
		if h.SpeedTestURL, err = resolve(base, d.SpeedTestURL); err != nil {
			return device.Host{}, err
		}
	}
	return h, nil
}

// resolve turns a URL of the document, coordination_url or speed_test_url, into an
// absolute one: a value that starts with "/" is appended to the saved base URL and
// keeps its path; an absolute https URL is used as is. The device package refuses a
// speed_test_url that is not at the saved base URL's hostname and port.
func resolve(base *url.URL, v string) (string, error) {
	switch {
	case strings.HasPrefix(v, "//"):
		return "", invalid("a URL of the document is not a path or an https URL")
	case strings.HasPrefix(v, "/"):
		return base.Scheme + "://" + base.Host + strings.TrimRight(base.Path, "/") + v, nil
	case strings.HasPrefix(v, "https://"):
		return v, nil
	}
	return "", invalid("a URL of the document is not a path or an https URL")
}

func invalid(detail string) error { return fmt.Errorf("%w: %s", device.ErrInvalid, detail) }
