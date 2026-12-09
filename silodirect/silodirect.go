// Package silodirect carries Silo Direct media for one server and account.
//
// This file holds the facade's signatures (spec E1) with stub bodies: every
// call that can fail answers "internal", and every other call does nothing.
// It imports nothing from shunpike, so the Android bind and the Apple link
// build it before the core exists. The adapter replaces the bodies.
package silodirect

import "errors"

// errInternal is the stub answer; E1 passes errors across the bindings as the
// text of their code.
var errInternal = errors.New("internal")

// Client is one server and account's Direct media client.
type Client struct{}

// New creates a client. It opens nothing on the network.
func New(c *Config) (*Client, error) { return nil, errInternal }

// Config holds what New needs.
type Config struct {
	BaseURL  string // the saved base URL; https only (rule 8)
	DeviceID string // the app's X-Silo-Device-Id value
	NodeKey  []byte // 32-byte node private key from the shim's store; empty makes a new one
}

// SetCapability takes the capability document, as fetched.
func (c *Client) SetCapability(doc string) error { return errInternal }

// SetConnectionPath takes "automatic" or "direct_only".
func (c *Client) SetConnectionPath(path string) {}

// SetLocalRoute takes the app's Local route state.
func (c *Client) SetLocalRoute(active bool) {}

// SetTicket answers an enroll action. ErrStale if the enroll action was superseded.
func (c *Client) SetTicket(enrollID, ticket string, expiresAtUnixMs int64) error {
	return errInternal
}

// EnrollFailed takes the problem code of a failed enrollment.
func (c *Client) EnrollFailed(enrollID, code string) error { return errInternal }

// NoteIntent takes "detail" or "play".
func (c *Client) NoteIntent(kind string) {}

// MediaTransport returns "direct" or "regular" for a start body. On an
// automatic device it returns at once. On a direct_only device it waits up to
// the readiness budget for a two-sided path. Call it off the main thread.
func (c *Client) MediaTransport() string { return "" }

// OpenPlan takes playback_plan JSON and returns PlanRoute JSON.
func (c *Client) OpenPlan(plan string) (string, error) { return "", errInternal }

// ClosePlan ends one plan.
func (c *Client) ClosePlan(planID string) {}

// OpenProbe waits for readiness and returns ProbeRoute JSON.
func (c *Client) OpenProbe(sizeBytes int64) (string, error) { return "", errInternal }

// RecordReading takes a finished speed reading, Reading JSON.
func (c *Client) RecordReading(reading string) error { return errInternal }

// SpeedComparison returns Comparison JSON.
func (c *Client) SpeedComparison() string { return "" }

// Status returns Status JSON, including pending actions.
func (c *Client) Status() string { return "" }

// WaitChange returns the new generation; ErrClosed after Close.
func (c *Client) WaitChange(timeoutMs int64) (int64, error) { return 0, errInternal }

// Close ends the client.
func (c *Client) Close() error { return errInternal }

// NodeKey returns the node private key the client holds now, for the
// shim's secure store only. It never appears in an action, a log or a
// request.
func (c *Client) NodeKey() []byte { return nil }

// SetPlatform installs the process-wide platform state, PlatformState JSON
// (E2). A malformed value leaves the previous state and is logged.
func SetPlatform(state string) {}

// TrustVerifier checks a server chain with the platform's trust for host,
// the hostname of the URL being dialed. chainDER is the chain's DER
// certificates concatenated, leaf first.
type TrustVerifier interface {
	Verify(host string, chainDER []byte) error
}

// SetTrustVerifier installs the process-wide verifier. Android only.
func SetTrustVerifier(v TrustVerifier) {}
