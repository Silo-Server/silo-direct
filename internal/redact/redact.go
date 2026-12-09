// Package redact removes what must never reach an error text, a log line or the
// conformance driver's output: the query of a URL, which can hold a media token.
package redact

import (
	"context"
	"errors"
	"net"
	"regexp"
	"syscall"
)

// query matches a URL's query string up to the next space or quote.
var query = regexp.MustCompile(`\?[^\s"']*`)

// String drops every query string from s.
func String(s string) string { return query.ReplaceAllString(s, "?<query>") }

// Transport returns fixed text for a failed HTTP exchange. It names the kind of failure and nothing else: Go's url.Error keeps
// the whole request URL, and a loopback URL carries its token in the path, which no query regex removes.
func Transport(err error) string {
	var ne net.Error
	switch {
	case err == nil:
		return ""
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, context.DeadlineExceeded), errors.As(err, &ne) && ne.Timeout():
		return "timeout"
	case errors.Is(err, syscall.ECONNREFUSED):
		return "connection refused"
	case errors.Is(err, syscall.ECONNRESET):
		return "connection reset"
	}
	return "transport error"
}

// Error returns the text of err with every query string dropped, and "" for nil.
func Error(err error) string {
	if err == nil {
		return ""
	}
	return String(err.Error())
}
