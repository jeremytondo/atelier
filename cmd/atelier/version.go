package main

import (
	"fmt"
	"os"
	"runtime"
	"strings"

	"github.com/spf13/cobra"

	"github.com/jeremytondo/atelier/internal/host"
	"github.com/jeremytondo/atelier/internal/macapp"
	"github.com/jeremytondo/atelier/internal/rpc"
	"github.com/jeremytondo/atelier/internal/server"
	"github.com/jeremytondo/atelier/internal/serviceapi"
)

// The top-level build always belongs to the invoking CLI. Only the target
// contributes the server, OS and app facts.
type versions struct {
	AtelierVersion string               `json:"atelier_version"`
	Commit         string               `json:"commit,omitempty"`
	Dirty          bool                 `json:"dirty"`
	Access         string               `json:"access,omitempty"`
	Target         string               `json:"target"`
	Hostname       string               `json:"hostname,omitempty"`
	HostID         string               `json:"host_id,omitempty"`
	OSImageVersion string               `json:"os_image_version,omitempty"`
	Server         *serverBuild         `json:"server,omitempty"`
	ServerError    string               `json:"server_error,omitempty"`
	Core           *serviceapi.Versions `json:"core,omitempty"`
	Mac            *macapp.Versions     `json:"mac,omitempty"`
	MacError       string               `json:"mac_error,omitempty"`
}

type serverBuild struct {
	AtelierVersion string `json:"atelier_version,omitempty"`
	Commit         string `json:"commit,omitempty"`
	Dirty          *bool  `json:"dirty,omitempty"`
	APIRevision    int    `json:"api_revision"`
	APIMinRevision int    `json:"api_min_revision"`
	Compatibility  string `json:"compatibility"`
	NeedsRestart   *bool  `json:"needs_restart,omitempty"`
}

const (
	hostStatusMethod     = "host.status"
	atelierVersionMethod = "atelier.version"
)

func newVersionCmd(g *globalFlags) *cobra.Command {
	return &cobra.Command{
		Annotations: map[string]string{rpcMethod: serverStatusMethod + " " + hostStatusMethod + " " + atelierVersionMethod},
		Use:         "version [--json]",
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
			return g.live(cmd, func(t *globalFlags, c *cobra.Command) (any, error) {
				v, err := t.versions(c)
				if !g.json {
					fmt.Fprint(c.OutOrStdout(), v.text())
				}
				return v, err
			})
		},
	}
}

func (g *globalFlags) versions(cmd *cobra.Command) (versions, error) {
	if g.timeout < 0 {
		return versions{}, rpc.NewError(rpc.CodeBadRequest, "--request-timeout cannot be negative")
	}
	info := buildInfo()
	v := versions{AtelierVersion: info.Version, Commit: info.Commit, Dirty: info.Dirty, Target: g.server}
	var s server.Status
	err := g.callInto(cmd, serverStatusMethod, &s)
	local := g.server == "" || g.member != nil && g.member.Self
	if err != nil {
		if !local {
			v.ServerError = err.Error()
			return v, err
		}
		v.ServerError = err.Error()
	} else {
		if g.hostID != "" && s.HostID != g.hostID {
			return v, rpc.NewError(rpc.CodeRefused, "host identity changed")
		}
		v.HostID, g.hostID = s.HostID, s.HostID
		v.Server = &serverBuild{
			AtelierVersion: s.AtelierVersion, Commit: s.Commit,
			APIRevision: s.APIRevision, APIMinRevision: s.APIMinRevision, Compatibility: s.Compatibility(),
		}
		if s.HostID == "" && s.APIRevision > 0 {
			v.Access = "limited"
		} else {
			v.Server.Dirty = &s.Dirty
		}
	}
	if local {
		v.Target = "local"
		if image, ok := atelierLinux(); ok {
			v.OSImageVersion = image
		}
		if helper := macHelper(); (err != nil || s.Compatibility() != "compatible") && (helper.Path != "" || runtime.GOOS == "darwin") {
			report, err := helper.Report(cmd.Context())
			if err != nil {
				v.MacError = err.Error()
			} else {
				v.Mac = &report.Versions
			}
		}
	}
	if err != nil {
		return v, err
	}
	if s.Compatibility() != "compatible" {
		return v, rpc.NewError(rpc.CodeNotSupported, "incompatible API. Upgrade Atelier on that machine")
	}
	if v.Access == "limited" {
		return v, rpc.NewError(rpc.CodeRefused, "limited access. Server builds are unavailable to this caller")
	}
	var report serviceapi.AtelierVersion
	if err := g.callInto(cmd, atelierVersionMethod, &report); err != nil {
		return v, err
	}
	if report.Core.Running == "" {
		return v, rpc.NewError(rpc.CodeUnavailable, "missing running Core version")
	}
	v.Core = &report.Core
	v.Server.NeedsRestart = report.Core.NeedsRestart
	if report.Mac != nil {
		v.Mac = report.Mac
		v.MacError = ""
	}
	if report.MacError != "" {
		v.MacError = report.MacError
	}
	if v.MacError != "" {
		return v, rpc.NewError(rpc.CodeUnavailable, v.MacError)
	}
	if local {
		return v, nil
	}
	var h host.Status
	if err := g.callInto(cmd, hostStatusMethod, &h); err != nil {
		return v, err
	}
	if h.HostID != s.HostID {
		return versions{}, rpc.NewError(rpc.CodeUnavailable, "the selected machine changed during the version check")
	}
	v.Hostname, v.OSImageVersion = h.Hostname, h.OSImageVersion
	if h.Role == "mac" && report.Mac == nil {
		return v, rpc.NewError(rpc.CodeUnavailable, "Mac build report missing")
	}
	return v, nil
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
	add("Target", terminalField(target))
	if v.Server == nil {
		add("Atelier server", "unavailable: "+v.ServerError)
	} else {
		s := v.Server
		if v.Access != "" {
			add("Access", v.Access)
		}
		if s.AtelierVersion != "" {
			add("Atelier server", terminalField(s.AtelierVersion))
		}
		if s.Commit != "" {
			add("Server commit", formatCommit(s.Commit, s.Dirty != nil && *s.Dirty))
		}
		if s.NeedsRestart != nil && *s.NeedsRestart {
			add("Server restart", "pending to load the installed Core")
		}
		add("Server API", fmt.Sprintf("%d (minimum %d), %s", s.APIRevision, s.APIMinRevision, s.Compatibility))
	}
	if v.Core != nil {
		add("Installed Core", orDash(v.Core.Installed))
		add("Channel", v.Core.Channel)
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
