package macapp

import (
	"context"
	"errors"
	"os"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/jeremytondo/atelier/internal/rpc"
)

func TestVerifyReplacementHelperAgainstRunningCore(t *testing.T) {
	pid := strconv.Itoa(os.Getpid())
	var displays, cores, helpers int
	v := verifier{sign: func(ctx context.Context, args ...string) ([]byte, error) {
		if strings.Join(args, " ") == "-dv "+pid {
			displays++
			return []byte("TeamIdentifier=ABC1234567\n"), nil
		}
		if len(args) != 4 || args[0] != "--verify" || args[1] != "--strict" ||
			!strings.HasPrefix(args[2], "-R=anchor apple generic and ") ||
			!strings.Contains(args[2], `[subject.OU] = "ABC1234567"`) ||
			!strings.Contains(args[2], "1.2.840.113635.100.6.2.6") ||
			!strings.Contains(args[2], "1.2.840.113635.100.6.1.13") {
			t.Fatalf("unexpected verification %v", args)
		}
		switch args[3] {
		case pid:
			cores++
			if !strings.Contains(args[2], `identifier "com.elevenideas.Atelier.core"`) {
				t.Fatalf("missing core requirement: %v", args)
			}
			if cores == 1 {
				return nil, context.DeadlineExceeded
			}
		case "/helper", "123456789":
			helpers++
			if cores != 2 || !strings.Contains(args[2], `identifier "com.elevenideas.Atelier.cli"`) {
				t.Fatalf("unanchored helper verification: %v", args)
			}
			if helpers > 1 {
				return nil, errors.New("invalid signature")
			}
		default:
			t.Fatalf("unexpected target %v", args)
		}
		return nil, nil
	}}
	if err := v.check(t.Context(), "/helper"); err == nil || helpers != 0 {
		t.Fatal("authorized helper after failed core verification")
	}
	if err := v.check(t.Context(), "/helper"); err != nil {
		t.Fatal(err)
	}
	if err := v.check(t.Context(), "123456789"); err == nil {
		t.Fatal("authorized a different process after a successful path check")
	}
	if displays != 2 || cores != 2 || helpers != 2 {
		t.Fatalf("display/core/helper checks = %d/%d/%d", displays, cores, helpers)
	}
}

func TestCannotAnchorUntrustedCore(t *testing.T) {
	for _, output := range []string{"TeamIdentifier=not set", "TeamIdentifier=ABCD\n", "TeamIdentifier=ABC1234567 or true", "TeamIdentifier=ABC1234567\nTeamIdentifier=XYZ1234567"} {
		v := verifier{sign: func(context.Context, ...string) ([]byte, error) { return []byte(output), nil }}
		if _, err := v.anchor(t.Context()); err == nil {
			t.Fatalf("accepted %q", output)
		}
	}
	if _, err := (Helper{Path: "/unverified"}).Report(t.Context()); rpc.AsError(err).Data.Code != rpc.CodeRefused {
		t.Fatalf("path alone should never permit launch: %v", err)
	}
}

func TestConcurrentVersionReads(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		calls := 0
		read := sharedVersions(t.Context(), func(ctx context.Context) (Report, error) {
			calls++
			<-release
			return Report{Versions: Versions{State: "running"}}, ctx.Err()
		})
		ctx, cancel := context.WithCancel(t.Context())
		abandoned := make(chan error, 1)
		go func() { _, err := read(ctx); abandoned <- err }()
		synctest.Wait()
		results := make(chan Versions, 4)
		for range cap(results) {
			go func() { v, _ := read(t.Context()); results <- v }()
		}
		synctest.Wait()
		cancel()
		if err := <-abandoned; !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
		close(release)
		for range cap(results) {
			if v := <-results; v.State != "running" {
				t.Fatalf("version state %q", v.State)
			}
		}
		if _, err := read(t.Context()); err != nil || calls != 2 {
			t.Fatalf("wanted one shared and one fresh check, got %d (%v)", calls, err)
		}
	})
}

func TestVersionReadPanicReleasesWaiters(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		calls := 0
		read := sharedVersions(t.Context(), func(context.Context) (Report, error) {
			calls++
			if calls == 1 {
				<-release
				panic("report failure")
			}
			return Report{Versions: Versions{State: "running"}}, nil
		})
		results := make(chan error, 3)
		for range cap(results) {
			go func() { _, err := read(t.Context()); results <- err }()
		}
		synctest.Wait()
		close(release)
		for range cap(results) {
			if err := <-results; err == nil || rpc.AsError(err).Data.Code != rpc.CodeInternal {
				t.Fatalf("expected internal failure, got %v", err)
			}
		}
		if v, err := read(t.Context()); err != nil || v.State != "running" || calls != 2 {
			t.Fatalf("retry returned %+v, %v after %d calls", v, err, calls)
		}
	})
}
