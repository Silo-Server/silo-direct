package silodirect

import (
	"errors"
	"strings"

	"github.com/darthShadow/shunpike/device"

	"github.com/Silo-Server/silo-direct/internal/redact"
)

// codeError is an error that crosses a binding as its text: a code, then
// optionally ": " and a detail. The shims map the code to their typed errors.
type codeError struct{ code, detail string }

func (e *codeError) Error() string {
	if e.detail == "" {
		return e.code
	}
	return e.code + ": " + e.detail
}

// The codes of E1. A detail never holds a header value, a token or a URL query.
var (
	errStale       = &codeError{code: "stale"}
	errClosed      = &codeError{code: "closed"}
	errNotRunnable = &codeError{code: "plan_not_runnable"}
	errNotReady    = &codeError{code: "not_ready"}
	errInternal    = &codeError{code: "internal"}
)

// invalid returns invalid_argument with detail, redacted. Callers pass fixed text.
func invalid(detail string) error {
	return &codeError{code: "invalid_argument", detail: redact.String(detail)}
}

// coded maps any error the adapter or the core returns to one of E1's codes. An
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
	case errors.Is(err, device.ErrStale):
		return errStale
	case errors.Is(err, device.ErrClosed):
		return errClosed
	case errors.Is(err, device.ErrNotReady):
		return errNotReady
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
