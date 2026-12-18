package main

import (
	"encoding/json"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"unicode/utf8"

	"github.com/spf13/cobra"

	"github.com/jeremytondo/atelier/internal/fleet"
	"github.com/jeremytondo/atelier/internal/job"
	"github.com/jeremytondo/atelier/internal/rpc"
	"github.com/jeremytondo/atelier/internal/transfer"
)

func newCopyCmd(g *globalFlags) *cobra.Command {
	def := fleet.CommandMethods()[fleet.TransferMethod]
	var recursive, overwrite bool
	cmd := &cobra.Command{
		Use:   "cp SOURCE DESTINATION [-r] [--overwrite] [--no-wait] [--json]",
		Short: def.Summary,
		Long: def.Summary + "\n\n" + fleet.TransferHelp + `

Local paths may be relative. For peers use HOST:~/path or HOST:/absolute/path.
DESTINATION is the exact name to create. Waits for SHA-256 verification and
publication. Closing this command leaves the transfer.start job running.
Use --no-wait --json to get host_id and job_id, then job get, logs, wait or cancel.`,
		Example: `  atelier cp ./sample.bin vm4:~/inbox/sample.bin
  atelier cp vm4:~/inbox/sample.bin ./returned.bin
  atelier cp -r workstation:~/outbox/tree vm4:~/inbox/tree --no-wait --json`,
		Annotations: map[string]string{rpcMethod: def.Name, rpcArguments: "source destination recursive overwrite"},
		Args:        cobra.ArbitraryArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) != 2 {
				return rpc.NewError(rpc.CodeBadRequest, "supply SOURCE and DESTINATION. See atelier cp --help")
			}
			params := map[string]any{"recursive": recursive, "overwrite": overwrite}
			for i, k := range []string{"source", "destination"} {
				v := args[i]
				if v == "" || !utf8.ValidString(v) {
					return rpc.NewError(rpc.CodeBadRequest, "use a nonempty UTF-8 path").WithField(k)
				}
				if host, path := fleet.SplitTransferPath(v); host == fleet.Self && path == v && !strings.HasPrefix(path, "~/") {
					abs, err := resolveLocalPath(v)
					if err != nil {
						return rpc.NewError(rpc.CodeBadRequest, "cannot resolve local path; .. must cross existing directories, not symlinks").WithField(k)
					}
					v = abs
				} else if strings.Contains("/"+path+"/", "/../") {
					return rpc.NewError(rpc.CodeBadRequest, "use a peer or home-relative path without ..").WithField(k)
				}
				params[k] = v
			}
			ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
			defer stop()
			cmd.SetContext(ctx)
			raw, err := g.invoke(cmd, def, params)
			if err != nil {
				return err
			}
			if noWait(cmd) {
				return g.accepted(cmd, raw)
			}
			start, err := startedJob(def.Name, raw)
			if err != nil {
				return err
			}
			return g.waitResult(cmd, start, job.MaxWait, func(raw json.RawMessage) error {
				var result transfer.Result
				if json.Unmarshal(raw, &result) != nil {
					return rpc.NewError(rpc.CodeUnavailable, "invalid transfer result")
				}
				_, err := fmt.Fprintf(cmd.OutOrStdout(), "Copied and verified %d bytes.\n", result.Bytes)
				return err
			})
		},
	}
	cmd.Flags().BoolVarP(&recursive, "recursive", "r", false, def.Params.Properties["recursive"].Description)
	cmd.Flags().BoolVar(&overwrite, "overwrite", false, def.Params.Properties["overwrite"].Description)
	cmd.Flags().Bool("no-wait", false, "return the accepted coordinator job immediately")
	return cmd
}

// resolveLocalPath anchors relative paths on the physical working directory
// and refuses to collapse symlinks or missing directories through "..".
func resolveLocalPath(raw string) (string, error) {
	cur := "/"
	if !filepath.IsAbs(raw) {
		wd, err := os.Getwd()
		if err != nil {
			return "", err
		}
		cur, err = filepath.EvalSymlinks(wd)
		if err != nil {
			return "", err
		}
	}
	for _, part := range strings.Split(raw, string(filepath.Separator)) {
		switch part {
		case "", ".":
			continue
		case "..":
			info, err := os.Lstat(cur)
			if err != nil || !info.IsDir() {
				return "", os.ErrInvalid
			}
			cur = filepath.Dir(cur)
		default:
			cur = filepath.Join(cur, part)
		}
	}
	return cur, nil
}
