package serviceapi

import (
	"testing"
	"time"
)

// SetIntervals sets how often the versions are read, and each mise tool's
// behind is checked again, for t.
func SetIntervals(t *testing.T, versions, behind time.Duration) {
	v, b := versionsInterval, behindInterval
	versionsInterval, behindInterval = versions, behind
	t.Cleanup(func() { versionsInterval, behindInterval = v, b })
}

// TestCoreVersions compares and reads the channel of core versions in any
// of their forms: a tag, core/v0.5.0, a version, v0.5.0, or mise's, 0.5.0.
func TestCoreVersions(t *testing.T) {
	for _, tt := range []struct {
		running, installed string
		differs            *bool
		channel            string
	}{
		{"core/v0.5.0", "0.5.0", new(false), ChannelStable},
		{"v0.5.0", "core/v0.5.1", new(true), ChannelStable},
		{"core/v0.6.0-rc.1", "v0.6.0-rc.1", new(false), "rc"},
		{"devel-3cf51890", "0.5.0", nil, ChannelDev},
		{"core/devel-3cf51890", "", nil, ChannelDev},
	} {
		got := coreDiffers(tt.running, tt.installed)
		if (got == nil) != (tt.differs == nil) || got != nil && *got != *tt.differs {
			t.Errorf("coreDiffers(%q, %q) = %v, want %v", tt.running, tt.installed, got, tt.differs)
		}
		if got := coreChannel(tt.running); got != tt.channel {
			t.Errorf("coreChannel(%q) = %q, want %q", tt.running, got, tt.channel)
		}
	}
}
