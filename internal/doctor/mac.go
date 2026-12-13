package doctor

import (
	"fmt"
	"slices"

	"github.com/jeremytondo/atelier/internal/macapp"
	"github.com/jeremytondo/atelier/internal/server"
)

// Only the server knows whether the provider actually registered. A running
// app may be connected to an older server that rejected its registration.
func macChecks(report macapp.Report, err error, running *server.Status) []Check {
	var checks []Check
	if err != nil {
		checks = append(checks, Check{Name: "Mac app", Detail: "Native checks unavailable. " + err.Error()})
	}
	for _, check := range report.Checks {
		checks = append(checks, Check(check))
	}
	build := Check{Name: "Server build"}
	provider := Check{Name: "Mac provider"}
	if running == nil {
		build.Detail = "Unavailable. Run atelier server start and check atelier server logs."
		provider.Detail = "Unavailable until the local server answers. Run atelier server start."
	} else {
		build.Detail = fmt.Sprintf("%s, API %d (%s)", running.AtelierVersion, running.APIRevision, running.Compatibility())
		build.OK = running.Compatibility() == "compatible"
		if !build.OK {
			build.Detail += ". Update the CLI and server, then run atelier server restart after any operations finish."
		}
		v := report.Versions
		if v.Installed != nil && v.Installed.Core != "" && v.Installed.Core != running.AtelierVersion {
			build.Detail += ". Installed app bundles " + v.Installed.Core
			if v.Update != "in_progress" && v.RestartPhase == "" {
				build.OK = false
				build.Detail += ". After operations finish, run atelier server restart."
			}
		}
		provider.OK = slices.Contains(running.Capabilities, "mac")
		if provider.OK {
			provider.Detail = "Registered with the local server."
		} else {
			provider.Detail = "Not registered. Open Atelier.app, check the server API version and run atelier server logs."
		}
	}
	return append(checks, build, provider)
}
