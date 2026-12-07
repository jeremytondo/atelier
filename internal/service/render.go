package service

import (
	"bytes"
	"encoding/xml"
	"fmt"
	"slices"
	"strings"
	"text/template"
)

// marker is in every file install writes. Uninstall only removes a file that
// carries it, and install only replaces one that does.
const marker = "Installed by `atelier server install`; `atelier server uninstall` removes it."

var systemdUnit = template.Must(template.New("atelier.service").Parse(`# ` + marker + `
[Unit]
Description=Atelier server
Documentation=https://github.com/jeremytondo/atelier

[Service]
Type=simple
ExecStart={{.ExecStart}}
Restart=on-failure
RestartSec=2

[Install]
WantedBy=default.target
`))

// The plist's comment can't hold "--", which no note does.
var launchdPlist = template.Must(template.New("plist").Funcs(template.FuncMap{"xml": xmlEscape}).Parse(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<!-- {{.Note}} -->
<plist version="1.0">
<dict>
	<key>Label</key>
	<string>{{xml .Label}}</string>
	<key>ProgramArguments</key>
	<array>
{{- range .Args}}
		<string>{{xml .}}</string>
{{- end}}
	</array>
{{- if .Path}}
	<key>EnvironmentVariables</key>
	<dict>
		<key>PATH</key>
		<string>{{xml .Path}}</string>
	</dict>
{{- end}}
	<key>RunAtLoad</key>
	<true/>
	<key>KeepAlive</key>
	<dict>
		<key>SuccessfulExit</key>
		<false/>
	</dict>
	<key>StandardOutPath</key>
	<string>{{xml .Log}}</string>
	<key>StandardErrorPath</key>
	<string>{{xml .Log}}</string>
</dict>
</plist>
`))

// Render returns the systemd unit or launchd plist that runs the server.
func (m *Manager) Render() ([]byte, error) {
	args := m.args()
	// Only what the platform's definition holds is checked.
	emitted := args
	if m.Platform == MacOS {
		emitted = append(slices.Clone(args), m.Path, m.LogPath())
	}
	for _, arg := range emitted {
		if strings.ContainsAny(arg, "\x00\n\r") {
			return nil, fmt.Errorf("%q can't go in a service definition: it holds a newline or NUL", arg)
		}
	}
	var buf bytes.Buffer
	var err error
	switch m.Platform {
	case Linux:
		quoted := make([]string, len(args))
		for i, arg := range args {
			quoted[i] = systemdQuote(arg)
		}
		err = systemdUnit.Execute(&buf, struct{ ExecStart string }{strings.Join(quoted, " ")})
	case MacOS:
		return renderPlist(marker, Label, m.Path, m.LogPath(), args)
	default:
		err = unsupported(m.Platform)
	}
	if err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// renderPlist renders a LaunchAgent's plist, headed by note, that runs
// args, with PATH set to path unless it's empty, and logs to log.
func renderPlist(note, label, path, log string, args []string) ([]byte, error) {
	var buf bytes.Buffer
	err := launchdPlist.Execute(&buf, struct {
		Note, Label, Path, Log string
		Args                   []string
	}{note, label, path, log, args})
	return buf.Bytes(), err
}

// args is the server's command line. It names both sockets, so the server
// listens exactly where Tailscale Serve was pointed, whatever environment
// the service manager gives it.
func (m *Manager) args() []string {
	return []string{m.Binary, "server", "run", "--socket", m.Socket, "--serve-socket", m.ServeSocket}
}

// systemdQuote quotes one ExecStart argument as systemd.service(5) reads it:
// % and $ are doubled so they're not expanded as specifiers or variables,
// and an argument with spaces, quotes, backslashes or semicolons goes in
// double quotes, with its backslashes and quotes escaped.
func systemdQuote(arg string) string {
	quote := arg == "" || strings.ContainsAny(arg, " \t\"'\\;")
	if quote {
		arg = strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(arg)
	}
	arg = strings.NewReplacer("%", "%%", "$", "$$").Replace(arg)
	if quote {
		return `"` + arg + `"`
	}
	return arg
}

// xmlEscape escapes s for XML text.
func xmlEscape(s string) (string, error) {
	var buf bytes.Buffer
	if err := xml.EscapeText(&buf, []byte(s)); err != nil {
		return "", err
	}
	return buf.String(), nil
}
