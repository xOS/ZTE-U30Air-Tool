package powerkey

import "time"

const (
	shutdownHold = 3 * time.Second
	restartHold  = 5 * time.Second
)

type powerAction int

const (
	tap powerAction = iota
	shutdown
	restart
)

func releasedAfter(held time.Duration) powerAction {
	switch {
	case held >= restartHold:
		return restart
	case held >= shutdownHold:
		return shutdown
	default:
		return tap
	}
}

// powerTaps suppresses repeats within a burst when the user wants to block
// the firmware's double-tap SIM switch. Shutdown and reboot bypass the filter.
type powerTaps struct{ last time.Duration }

func (t *powerTaps) forward(now time.Duration, block bool) bool {
	gap := now - t.last
	first := t.last == 0
	t.last = now
	return !block || first || gap >= 700*time.Millisecond
}
