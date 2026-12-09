// Package redact removes what must never reach an error text, a log line or the
// conformance driver's output: the query of a URL, which can hold a media token.
package redact

import "regexp"

// query matches a URL's query string up to the next space or quote.
var query = regexp.MustCompile(`\?[^\s"']*`)

// String drops every query string from s.
func String(s string) string { return query.ReplaceAllString(s, "?<query>") }

// Error returns the text of err with every query string dropped, and "" for nil.
func Error(err error) string {
	if err == nil {
		return ""
	}
	return String(err.Error())
}
