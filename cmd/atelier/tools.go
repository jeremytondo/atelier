package main

import (
	"bufio"
	"cmp"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/signal"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/spf13/cobra"
	"golang.org/x/term"

	"github.com/jeremytondo/atelier/internal/fleet"
	"github.com/jeremytondo/atelier/internal/job"
	"github.com/jeremytondo/atelier/internal/miseapi"
	"github.com/jeremytondo/atelier/internal/rpc"
)

func newToolsCmd(g *globalFlags) *cobra.Command {
	root := &cobra.Command{Use: "tools", Short: "Inspect, compare and update global mise tools within configured requests", RunE: g.group}
	methods := miseapi.CommandMethods()
	fleetMethods := fleet.CommandMethods()
	var all, preview bool
	var confirm string
	status := &cobra.Command{Use: "status [TOOL...] [--json]", Short: methods["tools.status"].Summary, Args: cobra.ArbitraryArgs, Annotations: map[string]string{rpcMethod: "tools.status"}, RunE: func(cmd *cobra.Command, args []string) error {
		params, err := toolParams(args)
		if err != nil {
			return err
		}
		// Measure the terminal before live buffers each host's output.
		width := toolsWidth(cmd.OutOrStdout())
		return g.live(cmd, func(t *globalFlags, c *cobra.Command) (any, error) {
			raw, err := t.invoke(c, methods["tools.status"], params)
			if err != nil {
				return nil, err
			}
			var st miseapi.Report
			if json.Unmarshal(raw, &st) != nil || st.Tools == nil || !methods["tools.status"].Result.Matches(raw) {
				return nil, rpc.NewError(rpc.CodeUnavailable, "incomplete tools.status reply")
			}
			if !g.json {
				showToolStatus(c.OutOrStdout(), st, width)
			}
			for _, v := range st.Tools {
				if v.Allowed == "" || v.Latest == "" {
					return st, rpc.NewError(rpc.CodeUnavailable, "some release versions are unknown")
				}
			}
			return st, nil
		})
	}}
	compare := &cobra.Command{Use: "compare [TOOL...] [--all] [--json]", Args: cobra.ArbitraryArgs, Short: fleetMethods["tools.compare"].Summary, Annotations: map[string]string{rpcMethod: "tools.compare tools.list"}, RunE: func(cmd *cobra.Command, args []string) error {
		params, err := toolParams(args)
		if err != nil {
			return err
		}
		if len(g.hosts) > 0 {
			params["hosts"] = g.hosts
		}
		raw, err := g.coordinator().invoke(cmd, fleetMethods["tools.compare"], params)
		if err != nil {
			return coordinatorError(err)
		}
		var r fleet.ToolComparison
		if json.Unmarshal(raw, &r) != nil || r.Groups == nil || len(r.Hosts) == 0 {
			return rpc.NewError(rpc.CodeUnavailable, "invalid tools.compare response")
		}
		if g.json {
			if err := printJSON(cmd.OutOrStdout(), raw); err != nil {
				return err
			}
		} else {
			showComparison(cmd.OutOrStdout(), r, all)
		}
		if r.Usable < len(r.Hosts) {
			return exitError{exitCode(rpc.CodeUnavailable)}
		}
		return nil
	}}
	compare.Flags().BoolVar(&all, "all", false, "show matching tools too (JSON always includes all groups)")
	update := &cobra.Command{Use: "update [TOOL...] [--preview | --confirm PREVIEW_ID] [--no-wait] [--json]", Args: cobra.ArbitraryArgs, Short: "Update within each configured request. Review multi-host changes first.", Long: "Use --preview for a read-only plan. Confirm it once on this coordinator within ten minutes. Without --preview a single host updates directly. A multi-host selection needs interactive approval or --confirm on a later invocation.", Annotations: map[string]string{rpcMethod: "tools.update tools.preview tools.confirm"}, RunE: func(cmd *cobra.Command, args []string) error {
		params, err := toolParams(args)
		if err != nil {
			return err
		}
		reviewed := g.multiple() || preview || cmd.Flags().Changed("confirm")
		if reviewed && len(g.endpoints) > 0 {
			return rpc.NewError(rpc.CodeBadRequest, "reviewed updates use the local coordinator. Set ATELIER_SOCKET")
		}
		if cmd.Flags().Changed("confirm") && (confirm == "" || len(args) > 0 || len(g.hosts) > 0 || preview) {
			return rpc.NewError(rpc.CodeBadRequest, "--confirm takes a preview ID alone. Omit tools, --host and --preview")
		}
		if preview && noWait(cmd) {
			return rpc.NewError(rpc.CodeBadRequest, "--no-wait requires an accepted job. Omit --preview")
		}
		t, def := g, methods["tools.update"]
		if reviewed {
			t = g.coordinator()
			if confirm == "" {
				names := g.hosts
				if names == nil {
					names = []string{fleet.Self}
				}
				params["hosts"] = names
				raw, err := t.invoke(cmd, fleetMethods["tools.preview"], params)
				if err != nil {
					return coordinatorError(err)
				}
				var plan fleet.Preview
				if json.Unmarshal(raw, &plan) != nil || plan.PreviewID == "" || len(plan.Targets) == 0 {
					return rpc.NewError(rpc.CodeUnavailable, "invalid tools.preview response")
				}
				if preview {
					if g.json {
						return printJSON(cmd.OutOrStdout(), raw)
					}
					return t.fleetPreview(cmd, plan, true)
				}
				if g.json || !toolsTerminal(cmd.InOrStdin()) || !toolsTerminal(cmd.OutOrStdout()) {
					if g.json {
						err = printValue(cmd.OutOrStdout(), struct {
							fleet.Preview
							Required bool `json:"confirmation_required"`
						}{plan, true})
					} else {
						err = t.fleetPreview(cmd, plan, true)
						fmt.Fprintln(cmd.OutOrStdout(), "confirmation_required")
					}
					if err != nil {
						return err
					}
					return exitError{2}
				}
				if err := t.fleetPreview(cmd, plan, false); err != nil {
					return err
				}
				fmt.Fprint(cmd.OutOrStdout(), "Proceed? [y/N] ")
				answer, err := bufio.NewReader(cmd.InOrStdin()).ReadString('\n')
				if err != nil || !slices.Contains([]string{"y", "yes"}, strings.ToLower(strings.TrimSpace(answer))) {
					return rpc.NewError(rpc.CodeRefused, "declined. No tools changed")
				}
				confirm = plan.PreviewID
			}
			params = map[string]any{"preview_id": confirm}
			def = fleetMethods["tools.confirm"]
		}
		ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		cmd.SetContext(ctx)
		raw, err := t.invoke(cmd, def, params)
		if err != nil {
			return err
		}
		if noWait(cmd) {
			return t.accepted(cmd, raw)
		}
		if reviewed {
			return t.fleetUpgrade(cmd, nil, raw)
		}
		return t.toolsUpgrade(cmd, nil, raw)
	}}
	update.Flags().BoolVar(&preview, "preview", false, "prepare a plan without making changes")
	update.Flags().StringVar(&confirm, "confirm", "", "confirm a saved preview on this coordinator")
	update.Flags().Bool("no-wait", false, "return the accepted job before completion")
	root.AddCommand(status, compare, update)
	return root
}

var toolsTerminal = isTerminal

func toolParams(args []string) (map[string]any, error) {
	p := map[string]any{}
	if len(args) > 0 {
		for _, arg := range args {
			if strings.Contains(arg, "=") {
				return nil, rpc.NewError(rpc.CodeBadRequest, "pass tool names directly, for example atelier tools update node")
			}
		}
		if err := (miseapi.Params{Tools: args}).Validate(); err != nil {
			return nil, err
		}
		p["tools"] = args
	}
	return p, nil
}

func (g *globalFlags) invoke(cmd *cobra.Command, def rpc.MethodDefinition, params map[string]any) (json.RawMessage, error) {
	raw, err := encodeParams(params)
	if err != nil {
		return nil, err
	}
	if e := def.Params.ValidateParams(raw); e != nil {
		return nil, e
	}
	return g.callMethod(cmd, methodCommand{Method: def}, params, raw)
}

func toolsWidth(w io.Writer) int {
	if width, _ := strconv.Atoi(os.Getenv("COLUMNS")); width > 0 {
		return width
	}
	if f, ok := w.(*os.File); ok {
		if cols, _, err := term.GetSize(int(f.Fd())); err == nil && cols > 0 {
			return cols
		}
	}
	return 80
}

// A full commit after the version can otherwise widen three columns at once.
var longBuildHash = regexp.MustCompile(`\+([[:xdigit:]]{40}|[[:xdigit:]]{64})$`)

func toolStatusFields(tool miseapi.Row) [5]string {
	full := [5]string{
		terminalField(tool.Name),
		terminalField(cmp.Or(string(tool.Current), "missing")),
		terminalField(tool.Requested),
		terminalField(cmp.Or(string(tool.Allowed), "unknown")),
		terminalField(cmp.Or(string(tool.Latest), "unknown")),
	}
	short := full
	for _, i := range []int{1, 3, 4} {
		if hash := longBuildHash.FindString(full[i]); hash != "" {
			short[i] = strings.TrimSuffix(full[i], hash) + hash[:8] + "…"
		}
		// Never make two different builds in a row look identical.
		if j := slices.Index(short[:i], short[i]); j >= 0 && full[j] != full[i] {
			return full
		}
	}
	return short
}

func showToolStatus(w io.Writer, report miseapi.Report, width int) {
	if len(report.Tools) == 0 {
		fmt.Fprintln(w, "No matching global tools.")
		return
	}
	header := [5]string{"TOOL", "CURRENT", "REQUEST", "ALLOWED", "LATEST"}
	rows := make([][5]string, len(report.Tools))
	var widths [5]int
	for i, label := range header {
		widths[i] = len(label)
	}
	for i, tool := range report.Tools {
		rows[i] = toolStatusFields(tool)
		for j, value := range rows[i] {
			widths[j] = max(widths[j], utf8.RuneCountInString(value))
		}
	}

	// Stack narrow reports instead of splitting most versions across lines.
	total := 2 * (len(header) - 1)
	for _, n := range widths {
		total += n
	}
	stack := total > width && width < 60
	if !stack {
		for total > width {
			widest := slices.Max(widths[:])
			widths[slices.Index(widths[:], widest)]--
			total--
		}
		printToolRow(w, header[:], widths[:])
	}
	for i, row := range rows {
		if stack {
			for j, value := range row {
				printToolRow(w, []string{header[j], value}, []int{7, max(1, width-9)})
			}
		} else {
			printToolRow(w, row[:], widths[:])
		}
		if note := report.Tools[i].Note; note != "" {
			printToolRow(w, []string{"  NOTE", terminalField(note)}, []int{6, max(1, width-8)})
		}
	}
}

func printToolRow(w io.Writer, fields []string, widths []int) {
	for more := true; more; {
		more = false
		var line strings.Builder
		for i, field := range fields {
			part, rest := splitToolCell(field, widths[i])
			fmt.Fprintf(&line, "%-*s  ", widths[i], part)
			fields[i] = rest
			more = more || rest != ""
		}
		fmt.Fprintln(w, strings.TrimRight(line.String(), " "))
	}
}

// Prefer a word or build boundary when wrapping a long cell.
func splitToolCell(s string, width int) (string, string) {
	for i := range s {
		if width == 0 {
			if j := strings.LastIndexAny(s[:i], " +/:"); j > 0 {
				i = j
				if s[j] == ':' || s[j] == '/' {
					i++
				}
			}
			return s[:i], strings.TrimLeft(s[i:], " ")
		}
		width--
	}
	return s, ""
}

func showComparison(w io.Writer, r fleet.ToolComparison, all bool) {
	width := toolsWidth(w)
	if r.Usable < 2 {
		fmt.Fprintln(w, "Fewer than two usable inventories.")
	}
	// Identical inventories can include several requests for the same tool.
	differs := map[string]bool{}
	for _, group := range r.Groups {
		if group.Count != r.Usable || !group.Configured {
			differs[group.Name] = true
		}
	}
	type row struct {
		fields [4]string
		hosts  []string
	}
	header := [4]string{"TOOL", "REQUEST", "INSTALLED", "COUNT"}
	widths := [4]int{}
	var rows []row
	add := func(fields [4]string, hosts []string) {
		for i, v := range fields {
			widths[i] = max(widths[i], utf8.RuneCountInString(v))
		}
		rows = append(rows, row{fields, hosts})
	}
	add(header, []string{"HOSTS"})
	for _, group := range r.Groups {
		if !all && !differs[group.Name] {
			continue
		}
		requested, installed := terminalField(group.Requested), terminalField(cmp.Or(string(group.Installed), "missing"))
		if !group.Configured {
			requested, installed = "unconfigured", "-"
		}
		add([4]string{terminalField(group.Name), requested, installed, strconv.Itoa(group.Count)}, group.Hosts)
	}
	if len(rows) == 1 {
		rows = nil
		if r.Usable >= 2 {
			fmt.Fprintln(w, "No differences.")
		}
	}
	for i, row := range rows {
		f := row.fields
		prefix := fmt.Sprintf("%-*s  %-*s  %-*s  %*s  ", widths[0], f[0], widths[1], f[1], widths[2], f[2], widths[3], f[3])
		if utf8.RuneCountInString(prefix)+len("HOSTS") > width {
			// Stack the fields when even the headings would wrap.
			if i == 0 {
				continue
			}
			for j, field := range f {
				if len(header[j])+2+utf8.RuneCountInString(field) > width {
					fmt.Fprintf(w, "%s\n  %s\n", header[j], field)
				} else {
					fmt.Fprintf(w, "%s  %s\n", header[j], field)
				}
			}
			prefix = "HOSTS  "
		}
		printHostNames(w, prefix, row.hosts, width)
	}
	for _, h := range r.Hosts {
		if h.Coverage.State != "ok" {
			state, host := terminalField(h.Coverage.State), terminalField(h.Host)
			if len(state)+len(host)+29 > width {
				fmt.Fprintf(w, "%s (excluded)\n  %s\n", state, host)
			} else {
				fmt.Fprintf(w, "%s (excluded from comparison)  %s\n", state, host)
			}
		}
	}
}

func printHostNames(w io.Writer, prefix string, hosts []string, width int) {
	indent := strings.Repeat(" ", utf8.RuneCountInString(prefix))
	line := prefix
	sep := ""
	for _, host := range hosts {
		name := terminalField(host)
		if utf8.RuneCountInString(line+sep+name) > width {
			fmt.Fprintln(w, strings.TrimRight(line, " "))
			if len(indent)+utf8.RuneCountInString(name) > width {
				indent = "  "
			}
			line, sep = indent, ""
		}
		line += sep + name
		sep = ", "
	}
	fmt.Fprintln(w, strings.TrimRight(line, " "))
}

const toolsWait = 15 * time.Minute

func (g *globalFlags) toolsUpgrade(cmd *cobra.Command, _ map[string]any, raw json.RawMessage) error {
	start, err := decodeSnapshot("tools.update", raw)
	if err != nil || start.JobID == "" || start.Kind != "tools.update" {
		return rpc.NewError(rpc.CodeUnavailable, "invalid tools.update reply. The upgrade may have started. Check job list on the same server")
	}
	raw, s, err := g.checkedWait(cmd, start, toolsWait)
	if err != nil {
		return err
	}
	var result miseapi.Result
	valid := true
	if s.State == job.Succeeded || s.Result != nil {
		valid = json.Unmarshal(s.Result, &result) == nil &&
			result.Upgraded != nil && result.Unchanged != nil && result.Unverified != nil &&
			(result.Outdated != nil || result.VerificationError != "")
	}
	if !valid {
		return rpc.Errorf(rpc.CodeUnavailable, "invalid upgrade result. %s and inspect tools status on the same server", g.waitHint(start))
	}
	if g.json {
		if err := g.printWait(cmd, raw, s); err != nil {
			return err
		}
	} else if s.Result != nil {
		showUpgrade(cmd.OutOrStdout(), result)
	}
	return g.jobEnded(cmd, s, "is still running after 15m")
}

func showUpgrade(w io.Writer, result miseapi.Result) {
	for _, u := range result.Upgraded {
		fmt.Fprintf(w, "%s  %s → %s", terminalField(u.Name), terminalField(cmp.Or(u.From, "missing")), terminalField(u.To))
		if u.RequestedBefore != u.RequestedAfter {
			fmt.Fprintf(w, "  (request %s → %s)", terminalField(u.RequestedBefore), terminalField(u.RequestedAfter))
		}
		fmt.Fprintln(w)
	}
	for _, v := range result.Unchanged {
		fmt.Fprintf(w, "%s  unchanged at %s (request %s)\n", terminalField(v.Name), terminalField(cmp.Or(v.Current, "missing")), terminalField(v.Requested))
	}
	for _, v := range result.Unverified {
		fmt.Fprintf(w, "%s  %s → unknown (previous request %s)\n", terminalField(v.Name), terminalField(cmp.Or(v.Current, "missing")), terminalField(v.Requested))
	}
	if result.Outdated != nil {
		for _, t := range *result.Outdated {
			fmt.Fprintf(w, "%s  still outdated (%s available)\n", terminalField(t.Name), terminalField(t.Latest))
		}
	}
	if result.VerificationError != "" {
		fmt.Fprintf(w, "Verification failed. Remaining updates unknown. %s\n", terminalField(result.VerificationError))
	} else if !result.Attempted {
		fmt.Fprintln(w, "Nothing to upgrade.")
	}
}
