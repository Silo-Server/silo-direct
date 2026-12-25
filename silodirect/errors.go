package silodirect

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"

	"github.com/darthShadow/shunpike/device"

	wireplan "github.com/Silo-Server/silo-direct/internal/plan"
	"github.com/Silo-Server/silo-direct/internal/redact"
)

// codeError is an error that crosses a binding as JSON: {"code":"<code>","detail":"<detail>"},
// with no detail member when the detail is empty. The shims parse it into their typed errors.
type codeError struct{ code, detail string }

func (e *codeError) Error() string {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	// A struct of two strings always encodes.
	_ = enc.Encode(struct {
		Code   string `json:"code"`
		Detail string `json:"detail,omitempty"`
	}{e.code, e.detail})
	return string(bytes.TrimRight(buf.Bytes(), "\n"))
}

// The error codes of contract v2. A detail never holds a header value, a token or a URL query.
var (
	errStale       = &codeError{code: "stale"}
	errClosed      = &codeError{code: "closed"}
	errNotRunnable = &codeError{code: "plan_not_runnable"}
	errNotReady    = &codeError{code: "not_ready"}
	errInternal    = &codeError{code: "internal"}
	errCancelled   = &codeError{code: "cancelled"}
)

// invalid returns invalid_argument with detail, redacted. Callers pass fixed text.
func invalid(detail string) error {
	return &codeError{code: "invalid_argument", detail: redact.String(detail)}
}

// coded maps any error the adapter or the core returns to one of the contract's codes. An
// error it does not know becomes "internal" with no detail, because its text could
// name a URL.
func coded(err error) error {
	if err == nil {
		return nil
	}
	var ce *codeError
	switch {
	case errors.As(err, &ce):
		return ce
	case errors.Is(err, context.Canceled):
		return errCancelled
	case errors.Is(err, device.ErrStale):
		return errStale
	case errors.Is(err, device.ErrClosed):
		return errClosed
	case errors.Is(err, device.ErrNotReady):
		return errNotReady
	case errors.Is(err, wireplan.ErrStreamHeaders):
		// The one plan refusal that names its field: the plan's own stream.headers, whose
		// text is fixed. Any other plan refusal may name a URL, so it has no detail.
		detail, _ := strings.CutPrefix(wireplan.ErrStreamHeaders.Error(), device.ErrNotRunnable.Error()+": ")
		return &codeError{code: "plan_not_runnable", detail: detail}
	case errors.Is(err, device.ErrNotRunnable):
		return errNotRunnable
	case errors.Is(err, device.ErrInvalid):
		detail, _ := strings.CutPrefix(err.Error(), device.ErrInvalid.Error()+": ")
		if detail == err.Error() {
			detail = ""
		}
		return invalid(detail)
	}
	return errInternal
}
