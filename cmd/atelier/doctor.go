package main

import (
	"context"
	"fmt"
	"os"
	"os/user"

	"github.com/spf13/cobra"

	"github.com/jeremytondo/atelier/internal/doctor"
	"github.com/jeremytondo/atelier/internal/integrations/rex"
	"github.com/jeremytondo/atelier/internal/integrations/t3"
	"github.com/jeremytondo/atelier/internal/integrations/tailscale"
	"github.com/jeremytondo/atelier/internal/rpc"
	"github.com/jeremytondo/atelier/internal/service"
	"github.com/jeremytondo/atelier/internal/setup"
)

// doctorConfig describes this machine for doctor, as role. Tests replace it.
var doctorConfig = defaultDoctorConfig

func defaultDoctorConfig(role string) doctor.Config {
	home, _ := os.UserHomeDir()
	owner := ""
	if me, err := user.Current(); err == nil {
		owner = me.Username
	}
	cfg := doctor.Config{
		Role: role,
		User: owner,
		Home: home,
		Path: os.Getenv("PATH"),
		Rex: func(ctx context.Context) (rex.Version, error) {
			var v rex.Version
			err := (&rex.CLI{Home: home}).Call(ctx, rex.MethodServerVersion, nil, &v)
			return v, err
		},
		T3: func(ctx context.Context) (t3.Environment, error) {
			_, env, err := (&t3.Client{Home: t3.Home(home)}).Environment(ctx)
			return env, err
		},
		Operator: tailscale.Operator,
	}
	if svc, err := serviceConfig(true); err != nil {
		cfg.ServiceErr = err
	} else {
		cfg.Service, cfg.ServiceErr = service.New(svc)
	}
	return cfg
}

func newDoctorCmd(g *globalFlags) *cobra.Command {
	return &cobra.Command{
		Use:   "doctor [--json]",
		Short: "Check how this machine's parts of Atelier fit together",
		Long: `Checks this machine, and changes nothing:

  atelier on PATH     one atelier, not several; on a desktop Mac, only
                      Atelier.app's, with no mise copy left beside it
  atelier service     the server runs and answers, and Tailscale Serve's
                      :8443 points at it
  tailscale operator  on a Linux workstation, the owner is Tailscale's
                      operator, so t3 pair --tailscale needs no sudo
  rex                 a Rex server answers, and speaks what Atelier reads
  rex service         on a workstation, Rex's service (rex.service, or
                      dev.atelier.rex on a Mac) runs, and Serve's :7297
                      points at its socket
  t3                  a T3 Code server answers, and describes itself as
                      Atelier expects

Rex and T3 Code are released on their own schedules, and the Atelier server
runs without them, so on a desktop one that's missing or stopped is only
noted; a workstation is expected to run both. atelier setup fixes most of
what doctor finds.

The checks use the role atelier setup chose for the machine, from
~/.config/mise/miserc.local.toml. It exits 1 when something needs fixing.
--json prints {"role", "checks": [{"name", "ok", "detail"}]}.`,
		Args: cobra.NoArgs,
		PreRunE: func(cmd *cobra.Command, _ []string) error {
			if g.host != "" {
				return g.fail(cmd, rpc.Errorf(rpc.CodeBadRequest, "%s works on this machine only; -H/--host doesn't apply", cmd.CommandPath()))
			}
			return nil
		},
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
