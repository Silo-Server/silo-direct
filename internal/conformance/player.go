package conformance

import "math"

const (
	// startBufferS is the media a player holds before it plays, at the start, after a seek and after a stall.
	startBufferS = 2.0
	// maxAheadS is the most media the player buffers ahead of its position.
	maxAheadS = 30.0
)

// player models a video player's buffer on wall-clock seconds since the play op.
// It buffers at most maxAheadS ahead, starts once startBufferS is buffered,
// consumes media at one second per second while it plays, and stalls when the
// buffer empties. The caller feeds it media seconds and steps it forward in time.
type player struct {
	now      float64 // seconds since play
	buffered float64
	position float64
	playing  bool
	// wait is what the player is waiting for while it is not playing.
	wait     string
	waitFrom float64

	startupS    float64
	seekS       float64
	stallTotalS float64
	stalls      []playerStall // start, in seconds since play, and length
}

type playerStall struct{ at, length float64 }

// newPlayer returns a player that has just been asked to play.
func newPlayer() *player { return &player{wait: "startup"} }

// room is the media seconds the buffer takes before it holds maxAheadS.
func (p *player) room() float64 { return math.Max(0, maxAheadS-p.buffered) }

// feed adds s seconds of media to the buffer.
func (p *player) feed(s float64) { p.buffered += s }

// seek moves the position to to seconds and empties the buffer.
func (p *player) seek(to float64) {
	p.position, p.buffered = to, 0
	if p.wait == "startup" {
		return
	}
	if p.playing || p.wait == "stall" {
		p.closeStall()
	}
	p.playing, p.wait, p.waitFrom = false, "seek", p.now
}

// closeStall records the stall that is open until now.
func (p *player) closeStall() {
	if p.wait == "stall" {
		l := p.now - p.waitFrom
		p.stalls = append(p.stalls, playerStall{p.waitFrom, l})
		p.stallTotalS += l
	}
}

// step moves the clock to now (seconds since play).
func (p *player) step(now float64) {
	dt := now - p.now
	if dt < 0 {
		return
	}
	p.now = now
	if p.playing {
		use := math.Min(dt, p.buffered)
		p.buffered -= use
		p.position += use
		if use < dt {
			p.playing, p.wait, p.waitFrom = false, "stall", now-(dt-use)
		}
	}
	if !p.playing && p.buffered >= startBufferS {
		switch p.wait {
		case "startup":
			p.startupS = now - p.waitFrom
		case "seek":
			p.seekS += now - p.waitFrom
		case "stall":
			p.closeStall()
		}
		p.playing, p.wait = true, ""
	}
}

// finish ends the play at now and closes a stall that is still open.
func (p *player) finish(now float64) {
	p.step(now)
	p.closeStall()
}
