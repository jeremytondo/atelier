package mactest

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jeremytondo/atelier/internal/rpc"
)

type execParams struct {
	actionParams
	DiscardOutput bool     `json:"discard_output,omitempty" doc:"Run with umask 077, discard both streams inside the guest and omit them from replies and evidence. Required for ephemeral test enrollment via stdin. Does not prevent a command writing files or displaying input."`
	Argv          []string `json:"argv" doc:"Program and literal arguments, up to 1024 strings and 128 KiB. Use /bin/sh -s with stdin for a script. No NUL bytes in arguments."`
	Stdin         string   `json:"stdin,omitempty" doc:"Exact UTF-8 input, up to 256 KiB. No newline is added."`
	StdinBase64   []byte   `json:"stdin_base64,omitempty" doc:"Alternative binary input in standard base64, up to 256 KiB decoded."`
}

type receipt struct {
	OutputDiscarded bool   `json:"output_discarded,omitempty"`
	Sequence        int    `json:"sequence"`
	Outcome         string `json:"outcome" doc:"exited includes the guest exit code, even on failure. transport_error means no dispatch. unknown means input may have run. captured and stopping acknowledge capture and stop."`
	ExitCode        *int   `json:"exit_code,omitempty"`
	Stdout          string `json:"stdout,omitempty" doc:"First 256 KiB, omitted if empty or returned in stdout_base64."`
	Stderr          string `json:"stderr,omitempty" doc:"First 256 KiB, omitted if empty or returned in stderr_base64."`
	StdoutBase64    []byte `json:"stdout_base64,omitempty" doc:"Binary or heavily escaped stdout."`
	StderrBase64    []byte `json:"stderr_base64,omitempty" doc:"Binary or heavily escaped stderr."`
	StdoutTruncated bool   `json:"stdout_truncated,omitempty"`
	StderrTruncated bool   `json:"stderr_truncated,omitempty"`
	File            string `json:"file,omitempty" doc:"Private evidence filename for mac_test.read."`
}

const streamLimit = 256 << 10

func (p execParams) payload() ([]byte, error) {
	if len(p.Argv) == 0 || len(p.Argv) > 1024 || p.Argv[0] == "" {
		return nil, rpc.NewError(rpc.CodeBadRequest, "expected a program and at most 1023 arguments")
	}
	var b bytes.Buffer
	for _, arg := range p.Argv {
		if strings.IndexByte(arg, 0) >= 0 || b.Len()+len(arg)+1 > 128<<10 {
			return nil, rpc.NewError(rpc.CodeBadRequest, "invalid or oversized argv")
		}
		b.WriteString(arg)
		b.WriteByte(0)
	}
	if p.Stdin != "" && p.StdinBase64 != nil || len(p.Stdin)+len(p.StdinBase64) > streamLimit {
		return nil, rpc.NewError(rpc.CodeBadRequest, "supply one input stream of at most 256 KiB")
	}
	b.WriteString(p.Stdin)
	b.Write(p.StdinBase64)
	return b.Bytes(), nil
}

// The only interpreter is inside the clone. Keep caller bytes off Tart's
// command line entirely. The agent can truncate stdin, so verify the whole
// envelope before dispatch. Drain both pipes past the retained prefixes.
// A successful Tart exit alone cannot attest a guest exit or complete output.
const guestExec = `
set -eu
mask=$(umask)
umask 077
d=$(mktemp -d "${TMPDIR:-/tmp}/atelier.XXXXXXXX")
trap 'rm -rf "$d"' EXIT
cat > "$d/input"
sum=$(shasum -a 256 < "$d/input")
if [ "${sum%% *}" != "$1" ]; then printf 'invalid input\n'; exit 0; fi
exec 3< "$d/input"
args=()
for ((i=0; i<$2; i++)); do
 IFS= read -r -d '' arg <&3
 args+=("$arg")
done
# A seek or fstat on fd 0 must never see the argv prefix.
cat <&3 > "$d/stdin"
exec 3<&-
if [ "$3" = true ]; then
 code=0
 ( exec -- "${args[@]}" ) < "$d/stdin" >/dev/null 2>&1 || code=$?
 printf '%d 0 0\n' "$code"
 exit 0
fi
mkfifo "$d/out" "$d/err"
drain() { head -c 262145 > "$1"; cat >/dev/null; }
drain "$d/stdout" < "$d/out" & out=$!
drain "$d/stderr" < "$d/err" & err=$!
code=0
( umask "$mask"; exec -- "${args[@]}" ) < "$d/stdin" > "$d/out" 2> "$d/err" || code=$?
wait "$out"
wait "$err"
printf '%d %d %d\n' "$code" "$(wc -c < "$d/stdout")" "$(wc -c < "$d/stderr")"
cat "$d/stdout" "$d/stderr"
`

func (w *workspace) dispatch(ctx context.Context, payload []byte, argc int, discard bool) receipt {
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	cmd := w.command(ctx, "exec", "-i", "probe", "/bin/bash", "-c", guestExec, "atelier", fmt.Sprintf("%x", sha256.Sum256(payload)), strconv.Itoa(argc), strconv.FormatBool(discard))
	var out output
	cmd.Stdin = bytes.NewReader(payload)
	cmd.Stdout = &out
	if !w.owned() || cmd.Start() != nil {
		return receipt{Outcome: "transport_error"}
	}
	err := cmd.Wait()
	if !w.owned() || ctx.Err() != nil || err != nil {
		return receipt{Outcome: "unknown"}
	}
	reply := parseReceipt(out.buf.Bytes())
	// Even an unexpected frame from the guest must not reach a receipt.
	if discard {
		return receipt{Outcome: reply.Outcome, ExitCode: reply.ExitCode, OutputDiscarded: true}
	}
	return reply
}

func parseReceipt(data []byte) receipt {
	if bytes.Equal(data, []byte("invalid input\n")) {
		return receipt{Outcome: "transport_error"}
	}
	header, body, ok := bytes.Cut(data, []byte("\n"))
	if !ok || len(header) > 17 {
		return receipt{Outcome: "unknown"}
	}
	var code, n, m int
	if _, err := fmt.Sscanf(string(header), "%d %d %d", &code, &n, &m); err != nil || code < 0 || code > 255 ||
		n < 0 || m < 0 || n > streamLimit+1 || m > streamLimit+1 ||
		n+m != len(body) || string(header) != fmt.Sprintf("%d %d %d", code, n, m) {
		return receipt{Outcome: "unknown"}
	}
	r := receipt{Outcome: "exited", ExitCode: &code, StdoutTruncated: n > streamLimit, StderrTruncated: m > streamLimit}
	r.Stdout, r.StdoutBase64 = stream(body[:min(n, streamLimit)])
	r.Stderr, r.StderrBase64 = stream(body[n : n+min(m, streamLimit)])
	return r
}

// Two streams must fit even through a relay's 1 MiB response limit.
func stream(data []byte) (string, []byte) {
	if utf8.Valid(data) {
		s := string(data)
		if b, _ := json.Marshal(s); len(b) <= 400<<10 {
			return s, nil
		}
	}
	return "", data
}
