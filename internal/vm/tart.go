package vm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"

	"github.com/jeremytondo/atelier/internal/job"
	"github.com/jeremytondo/atelier/internal/rpc"
)

const tartVersion = "2.43.0"

func tartPath(home string) string {
	return filepath.Join(home, ".local/share/mise/installs/tart", tartVersion, "tart.app/Contents/MacOS/tart")
}

func publicImage(version string) (string, bool) {
	match := validMacOS.FindStringSubmatch(version)
	if match == nil || releases[match[1]] == "" {
		return "", false
	}
	return "ghcr.io/cirruslabs/macos-" + releases[match[1]] + "-vanilla:" + version, true
}

func publicVersion(ref string) (string, bool) {
	_, version, _ := strings.Cut(ref, ":")
	image, ok := publicImage(version)
	return version, ok && image == ref
}

// env gives Tart a home of its own, which also keeps it from the user's
// registry logins. Automatic pruning could delete images behind our back.
func (m *manager) env() []string {
	return []string{"HOME=" + m.home, "PATH=/usr/bin:/bin:/usr/sbin:/sbin", "TART_HOME=" + m.home, "TART_NO_AUTO_PRUNE=1"}
}

func (m *manager) run(ctx context.Context, args ...string) (string, error) {
	if err := os.MkdirAll(m.home, 0o700); err != nil {
		return "", err
	}
	cmd := exec.CommandContext(ctx, m.tart, args...)
	cmd.Env, cmd.Dir = m.env(), m.home
	cmd.WaitDelay = 3 * time.Second
	var out, diagnostic bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &diagnostic
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return "", rpc.Errorf(rpc.CodeUnavailable, "tart %s failed: %v. %s", args[0], err, tail(diagnostic.String()))
	}
	return strings.TrimSpace(out.String()), nil
}

func tail(s string) string {
	s = strings.TrimSpace(s)
	if len(s) > 600 {
		s = s[len(s)-600:]
	}
	return s
}

type tartVM struct{ Name, Source, State string }

func (m *manager) tartList(ctx context.Context) ([]tartVM, error) {
	out, err := m.run(ctx, "list", "--format", "json")
	if err != nil {
		return nil, err
	}
	var vms []tartVM
	if err := json.Unmarshal([]byte(out), &vms); err != nil {
		return nil, fmt.Errorf("reading tart list: %w", err)
	}
	return vms, nil
}

func (m *manager) logPath(name string) string { return filepath.Join(m.home, "logs", name+".log") }

// The guest's virtual screen. Tart prints its one-time password at boot.
var screenURL = regexp.MustCompile(`vnc://:[^@\s]+@127\.0\.0\.1:\d+`)

func (m *manager) screenURL(name string) string {
	data, _ := os.ReadFile(m.logPath(name))
	return screenURL.FindString(string(data))
}

// launch starts Tart in a session of its own, so the guest outlives both the
// call and this server. A later server finds it again through Tart.
func (m *manager) launch(v VM) (exited <-chan struct{}, err error) {
	if err := os.MkdirAll(filepath.Dir(m.logPath(v.Name)), 0o700); err != nil {
		return nil, err
	}
	log, err := os.OpenFile(m.logPath(v.Name), os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, err
	}
	defer log.Close()
	args := []string{"run", "--no-graphics", "--vnc-experimental", "--no-audio", "--no-clipboard"}
	if v.Network == offline {
		// The Mac still reaches the guest. The guest reaches only the Mac.
		args = append(args, "--net-host")
	}
	cmd := exec.Command(m.tart, append(args, v.Name)...)
	cmd.Env, cmd.Dir = m.env(), m.home
	cmd.Stdout, cmd.Stderr = log, log
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	done := make(chan struct{})
	go func() { defer close(done); cmd.Wait() }()
	return done, nil
}

// holdScreen keeps one idle client on a VM's screen until the VM exits. About
// a minute after the last client leaves, macOS's screen server reaches a state
// in which the next client crashes the whole VM. Like Tart, the holder outlives
// this server, so a long outage or an update doesn't cost any VMs.
func holdScreen(address string) error {
	u, err := url.Parse(address)
	if err != nil {
		return err
	}
	cmd := exec.Command("/usr/bin/nc", "-d", u.Hostname(), u.Port())
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return err
	}
	go cmd.Wait()
	return nil
}

// boot starts v and waits for its screen, its SSH server and its desktop.
func (m *manager) boot(ctx context.Context, j *job.Job, v VM) (_ VM, err error) {
	ctx, cancel := context.WithTimeout(ctx, m.bootLimit)
	defer cancel()
	j.Progress("booting", nil)
	exited, err := m.launch(v)
	if err != nil {
		return v, err
	}
	defer func() {
		if err != nil {
			clean, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
			defer cancel()
			m.run(clean, "stop", v.Name, "--timeout", "5")
		}
	}()
	step := func(what string, probe func() bool) error {
		for !probe() {
			select {
			case <-exited:
				log, _ := os.ReadFile(m.logPath(v.Name))
				return rpc.Errorf(rpc.CodeUnavailable, "the VM exited before %s. If other guests are running on this Mac, macOS allows two in total. %s", what, tail(screenURL.ReplaceAllString(string(log), "")))
			case <-ctx.Done():
				if errors.Is(ctx.Err(), context.DeadlineExceeded) {
					return rpc.Errorf(rpc.CodeTimeout, "the VM booted but %s took longer than %s", what, m.bootLimit)
				}
				return ctx.Err()
			case <-time.After(m.poll):
			}
		}
		return nil
	}
	if err := step("its screen was ready", func() bool { return m.screenURL(v.Name) != "" }); err != nil {
		return v, err
	}
	if err := m.hold(m.screenURL(v.Name)); err != nil {
		return v, err
	}
	var g guest
	j.Progress("waiting for SSH", nil)
	if err := step("SSH was ready", func() bool {
		ip, err := m.run(ctx, "ip", v.Name)
		if err != nil {
			return false
		}
		g = m.connect(ip)
		out, err := g.run(ctx, command{argv: []string{"/usr/bin/sw_vers", "-productVersion"}})
		v.MacOS = strings.TrimSpace(string(out.stdout))
		return err == nil && out.code == 0
	}); err != nil {
		return v, err
	}
	j.Progress("waiting for the desktop", nil)
	if err := step("the desktop was ready", func() bool {
		out, err := g.run(ctx, command{argv: []string{"/usr/bin/pgrep", "-x", "Dock"}})
		return err == nil && out.code == 0
	}); err != nil {
		return v, err
	}
	v.State, v.Busy = running, ""
	// The lifetime can't change while this operation holds the claim.
	return v, m.save(v.Name, v)
}

// shutdown lets the guest flush its disk, then falls back to Tart.
func (m *manager) shutdown(ctx context.Context, j *job.Job, v VM) error {
	j.Progress("shutting down", nil)
	if ip, err := m.run(ctx, "ip", v.Name); err == nil {
		// The connection usually drops before a reply.
		short, cancel := context.WithTimeout(ctx, 10*time.Second)
		m.connect(ip).run(short, command{argv: []string{"/usr/bin/sudo", "-n", "/sbin/shutdown", "-h", "now"}})
		cancel()
		for deadline := m.now().Add(60 * time.Second); m.now().Before(deadline); {
			current, err := m.get(ctx, v.Name)
			if err != nil {
				return err
			}
			if current.State == stopped {
				return nil
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(m.poll):
			}
		}
	}
	current, err := m.get(ctx, v.Name)
	if err != nil || current.State == stopped {
		return err
	}
	j.Logf("the guest did not shut down by itself, so recent writes may be lost")
	_, err = m.run(ctx, "stop", v.Name, "--timeout", "10")
	return err
}

// guest connects to a running VM.
func (m *manager) guest(ctx context.Context, name string) (guest, error) {
	if err := m.awake(ctx, name); err != nil {
		return nil, err
	}
	ip, err := m.run(ctx, "ip", name)
	if err != nil {
		return nil, err
	}
	return m.connect(ip), nil
}

func (m *manager) awake(ctx context.Context, name string) error {
	if err := m.ready(); err != nil {
		return err
	}
	v, err := m.get(ctx, name)
	if err != nil {
		return err
	}
	switch v.State {
	case creating:
		return rpc.Errorf(rpc.CodeUnavailable, "%s is still being created. Wait for its vm.create job", name).WithField("vm")
	case stopped:
		return rpc.Errorf(rpc.CodeUnavailable, "%s is stopped. Use vm.start", name).WithField("vm")
	}
	return nil
}
