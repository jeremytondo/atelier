package fleet

import (
	"testing"
	"time"
)

// Timings are the fleet's timings, for tests to lower.
type Timings struct {
	Interval, Heartbeat, CallTimeout, MinBackoff, MaxBackoff, LocalTimeout time.Duration
}

// SetTimings sets the fleet's timings that tm sets, for the rest of t,
// which must set them before it starts a server that follows a fleet.
func SetTimings(t testing.TB, tm Timings) {
	for _, s := range []struct {
		v   *time.Duration
		set time.Duration
	}{
		{&interval, tm.Interval}, {&heartbeat, tm.Heartbeat}, {&callTimeout, tm.CallTimeout},
		{&minBackoff, tm.MinBackoff}, {&maxBackoff, tm.MaxBackoff}, {&localTimeout, tm.LocalTimeout},
	} {
		if s.set > 0 {
			old := *s.v
			*s.v = s.set
			t.Cleanup(func() { *s.v = old })
		}
	}
}
