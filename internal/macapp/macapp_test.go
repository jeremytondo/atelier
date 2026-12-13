package macapp

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func TestVerifyReplacementHelperAgainstOriginalTeam(t *testing.T) {
	var checks int
	sign := func(_ context.Context, args ...string) ([]byte, error) {
		checks++
		if checks == 1 && strings.Join(args, " ") == "-dv /core" {
			return []byte("Identifier=com.elevenideas.Atelier.core\nTeamIdentifier=ABC1234567\n"), nil
		}
		if len(args) != 4 || args[0] != "--verify" || args[1] != "--strict" || args[3] != "/helper" ||
			!strings.Contains(args[2], `identifier "com.elevenideas.Atelier.cli"`) ||
			!strings.Contains(args[2], `[subject.OU] = "ABC1234567"`) || !strings.Contains(args[2], "1.2.840.113635.100.6.1.13") {
			t.Fatalf("unexpected verification %v", args)
		}
		if checks == 2 {
			return nil, nil
		}
		return nil, errors.New("invalid signature")
	}
	verify := helperVerifier(t.Context(), sign, "/core", "/helper")
	if err := verify(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := verify(t.Context()); err == nil {
		t.Fatal("a previous success must not authorize the replacement")
	}
	for _, output := range []string{"TeamIdentifier=not set", "TeamIdentifier=ABCD\n", "TeamIdentifier=ABC1234567 or true"} {
		verify := helperVerifier(t.Context(), func(context.Context, ...string) ([]byte, error) { return []byte(output), nil }, "/core", "/helper")
		if err := verify(t.Context()); err == nil {
			t.Fatalf("accepted %q", output)
		}
	}
}
