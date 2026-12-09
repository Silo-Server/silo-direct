package redact

import (
	"errors"
	"net/url"
	"strings"
	"testing"
)

func TestStringDropsEveryQuery(t *testing.T) {
	cases := []struct{ in, want string }{
		{`Get "https://h.test/api/v2/stream/abc?st=SECRET&x=1": EOF`, `Get "https://h.test/api/v2/stream/abc?<query>": EOF`},
		{"two https://a.test/p?st=ONE and https://b.test/q?st=TWO end", "two https://a.test/p?<query> and https://b.test/q?<query> end"},
		{"no query here", "no query here"},
	}
	for _, c := range cases {
		if got := String(c.in); got != c.want {
			t.Errorf("String(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestErrorRedactsAURLError(t *testing.T) {
	err := &url.Error{Op: "Get", URL: "https://h.test/api/v2/stream/abc?st=SECRET", Err: errors.New("connection refused")}
	if got := Error(err); strings.Contains(got, "SECRET") {
		t.Fatalf("Error kept the token: %q", got)
	}
	if got := Error(nil); got != "" {
		t.Fatalf("Error(nil) = %q, want empty", got)
	}
}
