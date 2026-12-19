package main

import (
	"context"
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"runtime"

	"github.com/spf13/cobra"

	"github.com/jeremytondo/atelier/internal/command"
	"github.com/jeremytondo/atelier/internal/doctor"
	"github.com/jeremytondo/atelier/internal/integrations/gh"
	"github.com/jeremytondo/atelier/internal/integrations/mise"
	"github.com/jeremytondo/atelier/internal/integrations/rex"
	"github.com/jeremytondo/atelier/internal/integrations/t3"
	"github.com/jeremytondo/atelier/internal/integrations/tailscale"
	"github.com/jeremytondo/atelier/internal/service"
	"github.com/jeremytondo/atelier/internal/setup"
)

// machineDoctor describes this machine for doctor, as role.
func machineDoctor(role string) doctor.Config {
	home, _ := os.UserHomeDir()
	owner := ""
	if me, err := user.Current(); err == nil {
		owner = me.Username
	}
	// Use setup's gh even if this shell hasn't activated mise, or has
	// another gh first on PATH.
	ghPath := filepath.Join(home, ".local", "share", "mise", "shims", "gh")
	if _, err := os.Lstat(ghPath); !filepath.IsAbs(home) || os.IsNotExist(err) {
		ghPath = "gh"
	}
	cfg := doctor.Config{
		Role:         role,
		User:         owner,
		Home:         home,
		Path:         os.Getenv("PATH"),
		GitHubScopes: gh.GH{Path: ghPath, Dir: home}.Scopes,
		Rex: func(ctx context.Context) (rex.Version, error) {
			var v rex.Version
			err := (&rex.CLI{Home: home}).Call(ctx, rex.MethodServerVersion, nil, &v)
			return v, err
		},
		T3: func(ctx context.Context) (t3.Environment, error) {
			_, env, err := (&t3.Client{Home: t3.Home(home)}).Environment(ctx)
			return env, err
		},
		T3Service: func(ctx context.Context) (t3.ServiceStatus, error) {
			return t3.ReadServiceStatus(ctx, t3.Launcher(home))
		},
		Tailnet:  tailscale.Joined,
		Operator: tailscale.Operator,
		CoreInstalled: func(ctx context.Context) (bool, error) {
			path, err := mise.Find(home)
			if err != nil {
				return false, err
			}
			// In the home directory, as setup runs it, away from any
			// project's untrusted mise.toml.
			version, err := mise.Mise{Path: path, Streams: command.Streams{Dir: home}}.Installed(ctx, setup.CoreTool)
			return version != "", err
		},
	}
	if runtime.GOOS == "darwin" {
		cfg.Mac = macHelper().Report
	}
	if svc, err := serviceConfig(true); err != nil {
		cfg.ServiceErr = err
	} else {
		cfg.Service, cfg.ServiceErr = service.New(svc)
	}
	return cfg
}

// Tests substitute a complete machine so an offline doctor never inspects
// the developer's installation.
var doctorConfig = machineDoctor

func newDoctorCmd(g *globalFlags) *cobra.Command {
	return &cobra.Command{
		Use:   "doctor [--json]",
		Short: "Check how this machine's parts of Atelier fit together",
		Long: `Checks this machine without changing it. Contacts GitHub to check the
saved github.com login for read:packages, ignoring environment tokens.
Checks which atelier comes first on PATH, the Atelier service and its
tailnet listener on :8443, and Rex and T3 Code, with Rex's service and
Tailscale Serve's :7297 on a Linux workstation. On macOS also check app
builds, Accessibility, Login Items, Space order, configuration, updates and
the provider connection. Unavailable checks remain in the report, including
when the server is stopped. Exit 1 means something needs attention.

--json prints {"role", "checks": [{"name", "ok", "detail"}]}.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			home, _ := os.UserHomeDir()
			role := setup.RecordedRole(home)
			checks := doctor.Run(cmd.Context(), doctorConfig(role))
			var err error
			if g.json {
				err = printValue(cmd.OutOrStdout(), struct {
					Role   string         `json:"role"`
					Checks []doctor.Check `json:"checks"`
				}{role, checks})
			} else {
				if role == "" {
					role = "none chosen"
				}
				fmt.Fprintf(cmd.OutOrStdout(), "Role: %s\n", role)
				for _, line := range doctor.Lines(checks) {
					fmt.Fprintln(cmd.OutOrStdout(), line)
				}
			}
			if err != nil {
				return err
			}
			if doctor.Problems(checks) {
				return exitError{1}
			}
			return nil
		},
	}
}
