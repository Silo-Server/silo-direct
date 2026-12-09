package conformance

import (
	"math"
	"strings"
	"testing"
)

func near(a, b float64) bool { return math.Abs(a-b) < 1e-9 }

func TestPlayerStartsOnceTwoSecondsAreBuffered(t *testing.T) {
	p := newPlayer()
	p.feed(1.9)
	p.step(0.5)
	if p.playing {
		t.Fatal("the player started with 1.9 s buffered")
	}
	p.feed(0.2)
	p.step(0.8)
	if !p.playing || !near(p.startupS, 0.8) {
		t.Errorf("playing %v startup %v, want playing with startup 0.8", p.playing, p.startupS)
	}
}

func TestPlayerNeverBuffersPastThirtySeconds(t *testing.T) {
	p := newPlayer()
	p.feed(10)
	if got := p.room(); !near(got, 20) {
		t.Errorf("room = %v after 10 s, want 20", got)
	}
	p.feed(30)
	if got := p.room(); got != 0 {
		t.Errorf("room = %v with a full buffer, want 0", got)
	}
}

func TestPlayerStallsWhenTheBufferEmptiesAndNeedsTwoSecondsToResume(t *testing.T) {
	p := newPlayer()
	p.feed(3)
	p.step(0.1) // plays from 0.1
	p.step(3.1) // the 3 s are gone at exactly 3.1
	p.step(3.6)
	if p.playing || len(p.stalls) != 0 {
		t.Fatalf("playing %v stalls %v: the stall is still open", p.playing, p.stalls)
	}
	p.feed(1)
	p.step(4.0)
	if p.playing {
		t.Error("1 s buffered must not resume play")
	}
	p.feed(1)
	p.step(4.5)
	if !p.playing || len(p.stalls) != 1 || !near(p.stalls[0].at, 3.1) || !near(p.stalls[0].length, 1.4) || !near(p.stallTotalS, 1.4) {
		t.Errorf("playing %v stalls %+v total %v, want one stall from 3.1 s of 1.4 s", p.playing, p.stalls, p.stallTotalS)
	}
}

func TestPlayerSeekEmptiesTheBufferAndTimesTheWait(t *testing.T) {
	p := newPlayer()
	p.feed(5)
	p.step(0.1)
	p.step(1.1)
	p.seek(600)
	p.step(1.5)
	if p.playing || !near(p.position, 600) {
		t.Fatalf("playing %v position %v after the seek", p.playing, p.position)
	}
	p.feed(2)
	p.step(2.0)
	if !p.playing || !near(p.seekS, 0.9) || len(p.stalls) != 0 {
		t.Errorf("playing %v seek_s %v stalls %v, want seek_s 0.9 and no stall: the wait after a seek is not a stall", p.playing, p.seekS, p.stalls)
	}
}

func TestPlayerFinishClosesAnOpenStall(t *testing.T) {
	p := newPlayer()
	p.feed(2)
	p.step(0.0)
	p.step(1.0)
	p.finish(4.0)
	if len(p.stalls) != 1 || !near(p.stalls[0].at, 2.0) || !near(p.stalls[0].length, 2.0) {
		t.Errorf("stalls = %+v, want one from 2 s of 2 s", p.stalls)
	}
}

func TestParseRequestAndScript(t *testing.T) {
	good := `{"origin":"https://example.com","headers":{"Authorization":"x"},"tls_pin":"cGlu","item_id":"i","connection_path":"direct_only"}`
	r, err := ParseRequest([]byte(good))
	if err != nil || r.ConnectionPath != "direct_only" || r.Origin != "https://example.com" || r.Header("authorization") != "x" {
		t.Errorf("ParseRequest = %+v, %v", r, err)
	}
	if r, err = ParseRequest([]byte(`{"origin":"https://example.com/","item_id":"i"}`)); err != nil || r.ConnectionPath != "automatic" {
		t.Errorf("a request with no connection_path must default to automatic: %+v %v", r, err)
	}
	for name, bad := range map[string]string{
		"no item":       `{"origin":"https://example.com"}`,
		"path origin":   `{"origin":"https://example.com/api","item_id":"i"}`,
		"ftp":           `{"origin":"ftp://example.com","item_id":"i"}`,
		"user":          `{"origin":"https://u:p@example.com","item_id":"i"}`,
		"unknown key":   `{"origin":"https://example.com","item_id":"i","orgin":"x"}`,
		"bad path":      `{"origin":"https://example.com","item_id":"i","connection_path":"sometimes"}`,
		"not an object": `[]`,
	} {
		if _, err := ParseRequest([]byte(bad)); err == nil {
			t.Errorf("%s: want an error", name)
		}
	}
	ops, err := ParseScript([]byte(`[{"op":"detail","at_s":0},{"op":"play","at_s":1},{"op":"seek","at_s":2,"to_s":60},{"op":"stop","at_s":3}]`), "play")
	if err != nil || len(ops) != 4 || ops[2].ToS != 60 {
		t.Errorf("ParseScript = %+v, %v", ops, err)
	}
	for name, bad := range map[string]string{
		"unknown op":       `[{"op":"pause","at_s":0}]`,
		"seek before play": `[{"op":"seek","at_s":0,"to_s":5}]`,
		"time goes back":   `[{"op":"wait","at_s":2},{"op":"wait","at_s":1}]`,
		"not an array":     `{}`,
		"unknown field":    `[{"op":"wait","at":1}]`,
	} {
		if _, err := ParseScript([]byte(bad), "play"); err == nil {
			t.Errorf("%s: want an error", name)
		}
	}
	if _, err := ParseScript([]byte(`[{"op":"play","at_s":0},{"op":"seek","at_s":1,"to_s":5}]`), "cold"); err == nil || !strings.Contains(err.Error(), "cold") {
		t.Errorf("a seek in cold mode gave %v, want a refusal", err)
	}
}
