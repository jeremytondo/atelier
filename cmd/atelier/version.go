package main

import (
	"fmt"
	"os"
	"runtime"
	"slices"
	"strings"

	"github.com/spf13/cobra"

	"github.com/jeremytondo/atelier/internal/client"
	"github.com/jeremytondo/atelier/internal/host"
	"github.com/jeremytondo/atelier/internal/macapp"
	"github.com/jeremytondo/atelier/internal/rpc"
	"github.com/jeremytondo/atelier/internal/server"
)

// The top-level build always belongs to the invoking CLI. Only the target
// contributes the server, OS and app facts.
type versions struct {
	AtelierVersion string           `json:"atelier_version"`
	Commit         string           `json:"commit,omitempty"`
	Dirty          bool             `json:"dirty"`
	Target         string           `json:"target"`
	Hostname       string           `json:"hostname,omitempty"`
	HostID         string           `json:"host_id,omitempty"`
	OSImageVersion string           `json:"os_image_version,omitempty"`
	Server         *serverBuild     `json:"server,omitempty"`
	ServerError    string           `json:"server_error,omitempty"`
	Mac            *macapp.Versions `json:"mac,omitempty"`
	MacError       string           `json:"mac_error,omitempty"`
}

type serverBuild struct {
	AtelierVersion string `json:"atelier_version"`
	Commit         string `json:"commit,omitempty"`
	Dirty          bool   `json:"dirty"`
	APIRevision    int    `json:"api_revision"`
	APIMinRevision int    `json:"api_min_revision"`
	Compatibility  string `json:"compatibility"`
	NeedsRestart   *bool  `json:"needs_restart,omitempty"`
}

const (
	hostStatusMethod = "host.status"
	macVersionMethod = "host.mac_version"
)

func newVersionCmd(g *globalFlags) *cobra.Command {
	return &cobra.Command{
		Annotations: map[string]string{rpcMethod: serverStatusMethod + " " + hostStatusMethod + " " + macVersionMethod},
		Use:         "version [-S SERVER] [--json]",
		Short:       "Show the CLI build and the selected machine's server, OS and Mac app builds",
		Long: `Show this CLI's build, then the target's running server and API compatibility,
OS image and Mac app builds when applicable. Local reports retain available
facts with the server or app stopped. A remote server must answer.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			// mac/scripts/binary-version.sh verifies the binary itself before
			// signing. Keep that bare invocation independent of all services.
			if g.server == "" && cmd.Flags().NFlag() == 0 && os.Getenv("ATELIER_PACKAGE_BUILD_ONLY") == "1" {
				_, err := fmt.Fprintf(cmd.OutOrStdout(), "Atelier CLI  %s\n", buildInfo().Version)
				return err
			}
			v, err := g.versions(cmd)
			if err != nil {
				return err
			}
			if g.json {
				return printValue(cmd.OutOrStdout(), v)
			}
			_, err = fmt.Fprint(cmd.OutOrStdout(), v.text())
			return err
		},
	}
}

func (g *globalFlags) versions(cmd *cobra.Command) (versions, error) {
	if g.timeout < 0 {
		return versions{}, rpc.NewError(rpc.CodeBadRequest, "--timeout cannot be negative")
	}
	info := buildInfo()
	v := versions{AtelierVersion: info.Version, Commit: info.Commit, Dirty: info.Dirty, Target: g.server}
	local := client.IsLocal(g.server)
	var s server.Status
	if err := g.callInto(cmd, serverStatusMethod, &s); err != nil {
		if !local {
			return versions{}, err
		}
		v.ServerError = err.Error()
	} else {
		v.HostID = s.HostID
		v.Server = &serverBuild{
			AtelierVersion: s.AtelierVersion, Commit: s.Commit, Dirty: s.Dirty,
			APIRevision: s.APIRevision, APIMinRevision: s.APIMinRevision, Compatibility: s.Compatibility(),
		}
	}
	if local {
		v.Target = "local"
		if image, ok := atelierLinux(); ok {
			v.OSImageVersion = image
		}
		if helper := macHelper(); helper.Path != "" || runtime.GOOS == "darwin" {
			report, err := helper.Report(cmd.Context())
			if err != nil {
				v.MacError = err.Error()
			} else {
				v.addMac(report.Versions)
			}
		}
		return v, nil
	}
	var h host.Status
	if err := g.callInto(cmd, hostStatusMethod, &h); err != nil {
		return versions{}, err
	}
	if h.HostID != s.HostID {
		return versions{}, rpc.NewError(rpc.CodeUnavailable, "the selected machine changed during the version check")
	}
	v.Hostname, v.OSImageVersion = h.Hostname, h.OSImageVersion
	if h.Role == "mac" {
		var mac macapp.Versions
		if s.APIRevision < 6 {
			v.MacError = "the selected server predates Mac build reporting"
		} else if !slices.Contains(s.Capabilities, macapp.Capability) {
			v.MacError = "the selected server has no Mac helper. Check the installed Atelier.app on that machine"
		} else if err := g.callInto(cmd, macVersionMethod, &mac); err != nil {
			v.MacError = err.Error()
		} else {
			v.addMac(mac)
		}
	}
	return v, nil
}

func (v *versions) addMac(m macapp.Versions) {
	v.Mac = &m
	if v.Server != nil && m.Installed != nil && m.Installed.Core != "" {
		pending := m.Installed.Core != v.Server.AtelierVersion
		v.Server.NeedsRestart = &pending
	}
}

func (v versions) text() string {
	rows := [][2]string{{"Atelier CLI", v.AtelierVersion}}
	add := func(k, value string) { rows = append(rows, [2]string{k, value}) }
	if v.Commit != "" {
		add("CLI commit", formatCommit(v.Commit, v.Dirty))
	}
	target := v.Target
	if v.Hostname != "" {
		target += " (" + v.Hostname + ")"
	}
	add("Target", target)
	if v.Server == nil {
		add("Atelier server", "unavailable: "+v.ServerError)
	} else {
		s := v.Server
		add("Atelier server", s.AtelierVersion)
		if s.Commit != "" {
			add("Server commit", formatCommit(s.Commit, s.Dirty))
		}
		if s.NeedsRestart != nil && *s.NeedsRestart {
			add("Server restart", "pending to load the installed app's core")
		}
		add("Server API", fmt.Sprintf("%d (minimum %d), %s", s.APIRevision, s.APIMinRevision, s.Compatibility))
	}
	if v.OSImageVersion != "" {
		add("Atelier OS", v.OSImageVersion)
	}
	if v.MacError != "" {
		add("Mac app", "unavailable: "+v.MacError)
	}
	if m := v.Mac; m != nil {
		if m.Installed != nil {
			add("Installed app", m.Installed.String())
		} else {
			add("Installed app", "unavailable")
		}
		if m.Running != nil {
			add("Running app", m.Running.String())
		} else {
			add("Running app", strings.ReplaceAll(m.State, "_", " "))
		}
		if m.Update != "" {
			add("Update", strings.ReplaceAll(m.Update, "_", " "))
		}
		if m.RestartingAs != nil {
			add("Restart", m.RestartPhase+" → "+m.RestartingAs.String())
		}
	}
	return columns(rows)
}
