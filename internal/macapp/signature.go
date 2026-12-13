package macapp

import (
	"context"
	"fmt"
	"os"
	"regexp"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/jeremytondo/atelier/internal/rpc"
)

type codesign func(context.Context, ...string) ([]byte, error)

var teamLine = regexp.MustCompile(`(?m)^TeamIdentifier=([A-Z0-9]{10})$`)

// Match the Developer ID Application requirement in InstalledBuild.swift.
func requirement(identifier, team string) string {
	return fmt.Sprintf(`anchor apple generic and identifier "com.elevenideas.Atelier.%s" and certificate leaf[subject.OU] = "%s" and certificate 1[field.1.2.840.113635.100.6.2.6] exists and certificate leaf[field.1.2.840.113635.100.6.1.13] exists`, identifier, team)
}

func (sign codesign) verify(ctx context.Context, object, rule string) error {
	_, err := sign(ctx, "--verify", "--strict", "-R="+rule, object)
	return err
}

func signatureFailure(ctx context.Context, message string) error {
	if ctx.Err() != nil {
		return rpc.AsError(ctx.Err())
	}
	return rpc.NewError(rpc.CodeRefused, message)
}

// A numeric codesign target is the running process. Treat the displayed
// team as a candidate until the kernel's code passes the full requirement,
// including that team. Neither a replaced core path nor a helper supplies it.
func (sign codesign) helperRule(ctx context.Context) (string, error) {
	pid := strconv.Itoa(os.Getpid())
	out, err := sign(ctx, "-dv", pid)
	teams := teamLine.FindAllSubmatch(out, 2)
	if err != nil || len(teams) != 1 {
		return "", signatureFailure(ctx, "cannot identify the running Atelier core's signing team")
	}
	team := string(teams[0][1])
	if err := sign.verify(ctx, pid, requirement("core", team)); err != nil {
		return "", signatureFailure(ctx, "cannot verify the running Atelier core's signature")
	}
	return requirement("cli", team), nil
}

type verifier struct {
	sign codesign
	// A server can outlive its on-disk bundle. Remember only a successful
	// check of this process. Never cache a failure or a helper's validity.
	rule atomic.Pointer[string]
}

func (v *verifier) anchor(ctx context.Context) (string, error) {
	if rule := v.rule.Load(); rule != nil {
		return *rule, nil
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	rule, err := v.sign.helperRule(ctx)
	if err != nil {
		return "", err
	}
	v.rule.CompareAndSwap(nil, &rule)
	return *v.rule.Load(), nil
}

// Check the file before spawning and the actual suspended child before
// resuming. A rename between the two checks cannot authorize different code.
func (v *verifier) check(ctx context.Context, object string) error {
	rule, err := v.anchor(ctx)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if err := v.sign.verify(ctx, object, rule); err != nil {
		return signatureFailure(ctx, "cannot verify the Mac helper's signature. Check the installed Atelier.app build")
	}
	return nil
}
