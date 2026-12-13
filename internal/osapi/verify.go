package osapi

import (
	"context"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/jeremytondo/atelier/internal/integrations/bootc"
	"github.com/jeremytondo/atelier/internal/job"
	"github.com/jeremytondo/atelier/internal/linux"
)

func linuxBootID() string {
	b, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

var fullDigest = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)

func digest(e *bootc.Entry) string {
	if e != nil && e.Image != nil && fullDigest.MatchString(e.Image.ImageDigest) {
		return e.Image.ImageDigest
	}
	return ""
}

func deploymentChannel(entry *bootc.Entry) string {
	if entry == nil || entry.Image == nil {
		return ""
	}
	return strings.TrimPrefix(entry.Image.Image.Image, linux.Image+":")
}

func (s *service) expectBoot(entry *bootc.Entry, channel string, deployment bool) job.Verification {
	if channel == "" {
		channel = deploymentChannel(entry)
	}
	return job.Verification{PreviousBoot: s.bootID(), VerifyBy: time.Now().UTC().Add(s.window), Deployment: deployment, ExpectedDigest: digest(entry), ExpectedChannel: channel}
}

func (s *service) awaitShutdown(ctx context.Context, o *job.Job, until time.Time) error {
	expiry := time.NewTimer(time.Until(until))
	defer expiry.Stop()
	select {
	case <-ctx.Done():
	case <-expiry.C:
	case <-time.After(s.grace):
		o.Progress("Waiting for the requested reboot", nil)
		select {
		case <-ctx.Done():
		case <-expiry.C:
		}
	}
	return job.ErrUnverified
}

func (s *service) verifyBoot(ctx context.Context, v *job.Verification) (job.State, job.HistoricalResult, string) {
	v.Boot = s.bootID()
	if v.PreviousBoot == "" || v.Boot == "" {
		return job.Unknown, nil, "Linux boot identity unavailable"
	}
	if v.PreviousBoot == v.Boot {
		return job.Unknown, nil, "server restarted without evidence of a new boot"
	}
	observed, err := s.machine(nil, nil).State(ctx)
	if err != nil {
		if !v.Deployment {
			return job.Succeeded, nil, ""
		}
		return job.Unknown, nil, "new boot confirmed but bootc status unavailable"
	}
	result := Result{Status: StatusOf(observed)}
	v.ObservedDigest = digest(observed.BootedEntry)
	v.ObservedChannel = deploymentChannel(observed.BootedEntry)
	if !v.Deployment {
		return job.Succeeded, result, ""
	}
	if v.ExpectedDigest == "" || v.ObservedDigest == "" {
		return job.Unknown, result, "new boot confirmed but deployment digest unavailable"
	}
	if v.ExpectedDigest != v.ObservedDigest {
		return job.Failed, result, "booted image digest differs from the expected deployment"
	}
	if v.ExpectedChannel != "" {
		if v.ObservedChannel == "" || observed.Channel == "" || observed.Channel == "none" {
			return job.Unknown, result, "booted channel unavailable"
		}
		if v.ExpectedChannel != v.ObservedChannel {
			return job.Failed, result, "booted channel differs from the expected channel"
		}
		if v.ExpectedChannel != observed.Channel {
			return job.Failed, result, "configured channel differs from the expected channel"
		}
	}
	return job.Succeeded, result, ""
}
