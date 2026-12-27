package vm

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/jeremytondo/atelier/internal/rpc"
)

// Every public image has this published login.
const guestUser, guestPassword = "admin", "admin"

const streamLimit = 256 << 10

type command struct {
	argv  []string
	stdin []byte
	limit int // Bytes kept of each stream, or streamLimit.
}

type output struct {
	code                             int
	stdout, stderr                   []byte
	stdoutTruncated, stderrTruncated bool
}

type guest interface {
	// run fails only if the outcome is unknown or nothing ran. A command
	// that ran and failed is reported in its exit code.
	run(ctx context.Context, c command) (output, error)
}

var errUnknown = rpc.NewError(rpc.CodeTimeout, "the command started but its outcome is unknown, and it may still be running. Check the guest before repeating it")

type dialer func(ctx context.Context, addr string) (net.Conn, error)

type sshGuest struct {
	addr string
	dial dialer
}

func overSSH(ip string) guest { return sshGuest{net.JoinHostPort(ip, "22"), netcat} }

// netcat connects through the system's nc. macOS blocks a background service
// from its own VMs' network until someone approves a Local Network prompt on
// that Mac, but doesn't ask for its own tools.
func netcat(_ context.Context, addr string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	cmd := exec.Command("/usr/bin/nc", "-G", "10", host, port)
	in, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	return &pipeConn{Reader: out, Writer: in, close: sync.OnceFunc(func() {
		cmd.Process.Kill()
		cmd.Wait()
	})}, nil
}

// pipeConn is a net.Conn over a process. Callers bound it with Close, since
// pipes have no addresses or deadlines worth offering.
type pipeConn struct {
	io.Reader
	io.Writer
	close func()
}

func (c *pipeConn) Close() error                     { c.close(); return nil }
func (c *pipeConn) LocalAddr() net.Addr              { return &net.TCPAddr{} }
func (c *pipeConn) RemoteAddr() net.Addr             { return &net.TCPAddr{} }
func (c *pipeConn) SetDeadline(time.Time) error      { return errors.ErrUnsupported }
func (c *pipeConn) SetReadDeadline(time.Time) error  { return errors.ErrUnsupported }
func (c *pipeConn) SetWriteDeadline(time.Time) error { return errors.ErrUnsupported }

func (g sshGuest) run(ctx context.Context, c command) (output, error) {
	setup, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	conn, err := g.dial(setup, g.addr)
	if err != nil {
		return output{}, unreachable(err)
	}
	defer conn.Close()
	// Closing the connection is the only way to interrupt a handshake.
	inTime := context.AfterFunc(setup, func() { conn.Close() })
	defer inTime()
	client, chans, reqs, err := ssh.NewClientConn(conn, g.addr, &ssh.ClientConfig{
		User: guestUser,
		Auth: []ssh.AuthMethod{ssh.Password(guestPassword)},
		// Images share a published host key, so checking it proves nothing.
		HostKeyCallback: ssh.InsecureIgnoreHostKey(),
	})
	if err != nil {
		return output{}, unreachable(err)
	}
	session, err := ssh.NewClient(client, chans, reqs).NewSession()
	if err != nil {
		return output{}, unreachable(err)
	}
	if !inTime() {
		return output{}, unreachable(setup.Err())
	}
	limit := c.limit
	if limit == 0 {
		limit = streamLimit
	}
	stdout, stderr := prefix{limit: limit}, prefix{limit: limit}
	session.Stdin, session.Stdout, session.Stderr = bytes.NewReader(c.stdin), &stdout, &stderr
	defer context.AfterFunc(ctx, func() { conn.Close() })()
	if err := session.Start(quote(c.argv)); err != nil {
		return output{}, errUnknown
	}
	err = session.Wait()
	out := output{stdout: stdout.kept.Bytes(), stderr: stderr.kept.Bytes(), stdoutTruncated: stdout.dropped, stderrTruncated: stderr.dropped}
	var exit *ssh.ExitError
	switch {
	case err == nil:
		return out, nil
	case errors.As(err, &exit):
		out.code = exit.ExitStatus()
		if exit.Signal() != "" {
			out.code = 128 + signals[exit.Signal()]
		}
		return out, nil
	}
	return out, errUnknown
}

func unreachable(err error) error {
	return rpc.Errorf(rpc.CodeUnavailable, "could not reach the guest over SSH, and nothing ran: %v", err)
}

var signals = map[string]int{"HUP": 1, "INT": 2, "QUIT": 3, "ILL": 4, "TRAP": 5, "ABRT": 6, "FPE": 8, "KILL": 9, "SEGV": 11, "PIPE": 13, "ALRM": 14, "TERM": 15}

// prefix keeps the start of a stream and drains the rest, so a chatty
// command is never blocked on a full pipe.
type prefix struct {
	kept    bytes.Buffer
	limit   int
	dropped bool
}

func (p *prefix) Write(b []byte) (int, error) {
	n := min(len(b), p.limit-p.kept.Len())
	p.kept.Write(b[:n])
	p.dropped = p.dropped || n < len(b)
	return len(b), nil
}

// quote makes argv literal to the guest's login shell.
func quote(argv []string) string {
	words := make([]string, len(argv))
	for i, arg := range argv {
		words[i] = "'" + strings.ReplaceAll(arg, "'", `'\''`) + "'"
	}
	return strings.Join(words, " ")
}

const chunkLimit = 512 << 10

// Appending only at the expected size makes a repeated or reordered chunk
// harmless: the reply says where the file really ends.
const writeScript = `
set -eu
if [ "$2" -eq 0 ]; then
  cat > "$1"
elif [ "$(wc -c < "$1")" -eq "$2" ]; then
  cat >> "$1"
else
  wc -c < "$1"
  exit 9
fi
wc -c < "$1"
`

func write(ctx context.Context, g guest, path string, offset int64, data []byte) (int64, error) {
	out, err := g.run(ctx, command{argv: []string{"/bin/sh", "-c", writeScript, "write", path, strconv.FormatInt(offset, 10)}, stdin: data})
	if err != nil {
		return 0, err
	}
	size, parseErr := strconv.ParseInt(strings.TrimSpace(string(out.stdout)), 10, 64)
	switch {
	case out.code == 9 && parseErr == nil:
		return 0, rpc.Errorf(rpc.CodeRefused, "the file is %d bytes. Continue from that offset, or restart at 0", size).WithField("offset")
	case out.code != 0 || parseErr != nil:
		return 0, fileError(path, out)
	case size != offset+int64(len(data)):
		return 0, rpc.Errorf(rpc.CodeUnavailable, "the file is %d bytes after this write, not %d. Restart at offset 0", size, offset+int64(len(data)))
	}
	return size, nil
}

const readScript = `
set -eu
wc -c < "$1"
tail -c "+$(($2 + 1))" "$1" | head -c "$3"
`

func readFile(ctx context.Context, g guest, path string, offset int64) ([]byte, int64, error) {
	out, err := g.run(ctx, command{argv: []string{"/bin/sh", "-c", readScript, "read", path, strconv.FormatInt(offset, 10), strconv.Itoa(chunkLimit)}, limit: chunkLimit + 64})
	if err != nil {
		return nil, 0, err
	}
	head, data, _ := bytes.Cut(out.stdout, []byte("\n"))
	size, parseErr := strconv.ParseInt(strings.TrimSpace(string(head)), 10, 64)
	if out.code != 0 || parseErr != nil {
		return nil, 0, fileError(path, out)
	}
	return data, size, nil
}

func fileError(path string, out output) error {
	return rpc.Errorf(rpc.CodeRefused, "%s: %s", path, tail(string(out.stderr))).WithField("path")
}
