package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestBadArgumentsExitTwoAndPrintNothingOnStdout(t *testing.T) {
	dir := t.TempDir()
	req := filepath.Join(dir, "request.json")
	script := filepath.Join(dir, "script.json")
	if err := os.WriteFile(req, []byte(`{"origin":"https://example.com","item_id":"i","tls_pin":"cGlu"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(script, []byte(`[{"op":"play","at_s":0}]`), 0o600); err != nil {
		t.Fatal(err)
	}
	noPin := filepath.Join(dir, "nopin.json")
	if err := os.WriteFile(noPin, []byte(`{"origin":"https://example.com","item_id":"i"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cases := map[string][]string{
		"no flags":            {},
		"no script":           {"--request", req, "--state", dir},
		"bad mode":            {"--request", req, "--state", dir, "--script", script, "--mode", "fast"},
		"low power in cold":   {"--request", req, "--state", dir, "--script", script, "--mode", "cold", "--low-power"},
		"missing request":     {"--request", filepath.Join(dir, "none.json"), "--state", dir, "--script", script},
		"https without a pin": {"--request", noPin, "--state", dir, "--script", script},
		"extra argument":      {"--request", req, "--state", dir, "--script", script, "extra"},
		"unknown flag":        {"--bogus"},
	}
	for name, args := range cases {
		var out, errOut bytes.Buffer
		if code := run(context.Background(), args, &out, &errOut); code != exitRefused {
			t.Errorf("%s: exit %d, want 2", name, code)
		}
		if out.Len() != 0 {
			t.Errorf("%s: stdout holds %q, want nothing", name, out.String())
		}
		if strings.Contains(errOut.String(), "cGlu") {
			t.Errorf("%s: stderr holds the pin: %s", name, errOut.String())
		}
	}
}
