package vm

import (
	"context"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/jeremytondo/atelier/internal/job"
	"github.com/jeremytondo/atelier/internal/rpc"
	"github.com/jeremytondo/atelier/internal/server"
)

const capability = "vm"

type createParams struct {
	Name     string  `json:"name,omitempty" doc:"Up to 24 lowercase letters, digits or hyphens. Generated if absent."`
	MacOS    string  `json:"macos,omitempty" doc:"Version to run, such as 27.3. Supply this or image."`
	Image    string  `json:"image,omitempty" doc:"Image saved with vm.save. Supply this or macos."`
	Network  network `json:"network,omitempty" doc:"standard (default) has internet access. Use offline for software you don't trust. It can still reach this Mac."`
	Lifetime string  `json:"lifetime,omitempty" doc:"How long until Atelier deletes it, up to 168h. The default is 24h."`
	MemoryMB int     `json:"memory_mb,omitempty" doc:"The default and minimum is 4096."`
	CPUs     int     `json:"cpus,omitempty" doc:"The default is 4."`
}

type nameParams struct {
	VM string `json:"vm"`
}

type saveParams struct {
	VM    string `json:"vm"`
	Image string `json:"image" doc:"New image name."`
}

type imageParams struct {
	Image string `json:"image,omitempty" doc:"Saved image. Supply this or macos."`
	MacOS string `json:"macos,omitempty" doc:"Downloaded macOS version, which frees about 36 GB once no VM shares it."`
}

type extendParams struct {
	VM       string `json:"vm"`
	Lifetime string `json:"lifetime,omitempty" doc:"Counted from now, up to 168h. The default is 24h."`
}

type execParams struct {
	VM             string   `json:"vm"`
	Argv           []string `json:"argv" doc:"Program and arguments, passed literally. For shell syntax use [\"/bin/zsh\", \"-lc\", \"...\"]."`
	Stdin          string   `json:"stdin,omitempty"`
	TimeoutSeconds int      `json:"timeout_seconds,omitempty" doc:"1 to 3600. The default is 60."`
}

type execResult struct {
	ExitCode        int    `json:"exit_code"`
	Stdout          string `json:"stdout" doc:"The first 256 KiB. Bytes that aren't UTF-8 are replaced. Use vm.read for files."`
	Stderr          string `json:"stderr"`
	StdoutTruncated bool   `json:"stdout_truncated,omitempty"`
	StderrTruncated bool   `json:"stderr_truncated,omitempty"`
}

type writeParams struct {
	VM     string `json:"vm"`
	Path   string `json:"path" doc:"File in the guest. A relative path starts at /Users/admin. Its directory must exist."`
	Data   []byte `json:"data" doc:"Up to 512 KiB, in base64."`
	Offset int64  `json:"offset,omitempty" doc:"0 replaces the file. Otherwise it must equal the file's current size."`
}

type writeResult struct {
	Size int64 `json:"size" doc:"File size now, which is the next offset."`
}

type readParams struct {
	VM     string `json:"vm"`
	Path   string `json:"path"`
	Offset int64  `json:"offset,omitempty"`
}

type readResult struct {
	Data []byte `json:"data" doc:"Up to 512 KiB from offset, in base64."`
	Size int64  `json:"size" doc:"Size of the whole file. Read on until offset reaches it."`
}

type inputParams struct {
	VM         string   `json:"vm"`
	Actions    []action `json:"actions" doc:"Up to 50, run in order."`
	Screenshot bool     `json:"screenshot,omitempty" doc:"Return the screen afterwards. End with a wait if the app needs time to react."`
}

type inputResult struct {
	Screenshot *screenshot `json:"screenshot,omitempty"`
}

type deleted struct {
	Deleted string `json:"deleted"`
}

// Register adds vm.* to s. Discovery shows the methods on every platform, so
// an ineligible machine can say why.
func Register(s *server.Server) {
	home, _ := os.UserHomeDir()
	m := &manager{
		// Tart puts a socket below here, whose path macOS limits to 103
		// bytes. Application Support would leave too little for the name.
		home:      filepath.Join(home, ".local/share/atelier/vms"),
		tart:      tartPath(home),
		supported: runtime.GOOS == "darwin" && runtime.GOARCH == "arm64" && filepath.IsAbs(home),
		memory:    hostMemoryMB, space: freeSpace,
		connect: overSSH, dial: netcat, now: time.Now, bootLimit: 6 * time.Minute, poll: time.Second,
	}
	m.register(s)
	if m.supported {
		s.Go(func(ctx context.Context) {
			var pruned time.Time
			for {
				if m.ready() == nil {
					m.sweep(ctx)
					if time.Since(pruned) >= 24*time.Hour && m.prune(ctx) {
						pruned = time.Now()
					}
				}
				select {
				case <-ctx.Done():
					return
				case <-time.After(time.Minute):
				}
			}
		})
	}
}

func (m *manager) register(s *server.Server) {
	m.log = s.Logger()
	m.busy, m.sources, m.booting, m.screens = map[string]string{}, map[string]int{}, map[string]VM{}, map[string]*screen{}
	s.AddCapability(capability, func(context.Context) bool { return m.supported })
	reg, jobs := s.Registry(), s.Jobs()

	at := time.Date(2026, 12, 2, 15, 4, 5, 0, time.UTC)
	example := VM{Name: "try-273", State: running, Source: "27.3", MacOS: "27.3", Network: standard, MemoryMB: defaultMemory, CPUs: defaultCPUs, CreatedAt: at, ExpiresAt: at.Add(defaultLifetime)}
	const follow = "Returns a job. Use job.wait, or job.cancel to stop it. After a lost reply, check vm.list and job.list before repeating."

	read := func(name, summary string) rpc.Spec {
		return rpc.Spec{Name: name, Summary: summary, Safety: rpc.ReadOnly, Capability: capability}
	}
	change := func(name, summary string) rpc.Spec {
		return rpc.Spec{Name: name, Summary: summary, Safety: rpc.Mutating, Capability: capability, RequireRevision: true}
	}
	with := func(spec rpc.Spec, description string, examples ...rpc.Example) rpc.Spec {
		spec.Description, spec.Examples = description, examples
		return spec
	}

	rpc.Register(reg, with(read("vm.list", "List this Mac's throwaway VMs, the images they can start from and free slots."),
		"Only covers VMs that Atelier created with vm.create.",
		rpc.Example{Title: "One running VM", Params: struct{}{}, Result: listing{VMs: []VM{example}, Images: []Image{{MacOS: "27.3"}}, Slots: 1}},
	), func(ctx context.Context, _ struct{}) (listing, error) {
		if err := m.ready(); err != nil {
			return listing{}, err
		}
		return m.list(ctx)
	})

	job.RegisterStart[VM](reg, with(change("vm.create", "Create and boot a throwaway macOS VM that you fully control."),
		"The VM has no personal data or accounts, so run anything and grant any permission in it without asking. It is logged in as admin, password admin, with passwordless sudo. "+
			"The first use of a macOS version downloads about 31 GB. Later ones take a minute or two. "+follow,
		rpc.Example{Title: "Run a specific macOS version", Params: createParams{Name: "try-273", MacOS: "27.3"}, Result: job.ExampleStart("vm.create")},
		rpc.Example{Title: "Start from a saved image, without internet", Params: createParams{Image: "app-installed", Network: offline}, Result: job.ExampleStart("vm.create")},
	), func(ctx context.Context, p createParams) (job.Snapshot, error) { return m.startCreate(ctx, jobs, p) })

	job.RegisterStart[VM](reg, with(change("vm.start", "Boot a stopped VM."), follow,
		rpc.Example{Title: "Boot it again", Params: nameParams{"try-273"}, Result: job.ExampleStart("vm.start")},
	), func(ctx context.Context, p nameParams) (job.Snapshot, error) { return m.startBoot(ctx, jobs, p.VM) })

	job.RegisterStart[VM](reg, with(change("vm.stop", "Shut a VM down, keeping its disk and freeing its slot."), follow,
		rpc.Example{Title: "Free a slot", Params: nameParams{"try-273"}, Result: job.ExampleStart("vm.stop")},
	), func(ctx context.Context, p nameParams) (job.Snapshot, error) { return m.startStop(ctx, jobs, p.VM) })

	job.RegisterStart[Image](reg, with(change("vm.save", "Save a VM's disk as an image for vm.create."),
		"Shuts the VM down for a consistent disk, then boots it again if it was running. An image that goes unused for 14 days is deleted. "+follow,
		rpc.Example{Title: "Keep a prepared VM", Params: saveParams{"try-273", "app-installed"}, Result: job.ExampleStart("vm.save")},
	), func(ctx context.Context, p saveParams) (job.Snapshot, error) { return m.startSave(ctx, jobs, p) })

	rpc.Register(reg, with(change("vm.extend", "Change when a VM expires."), "",
		rpc.Example{Title: "Two more days", Params: extendParams{"try-273", "48h"}, Result: example},
	), func(ctx context.Context, p extendParams) (VM, error) {
		if err := m.ready(); err != nil {
			return VM{}, err
		}
		d, err := lifetime(p.Lifetime)
		if err != nil {
			return VM{}, err
		}
		if _, err := m.extend(p.VM, d); err != nil {
			return VM{}, err
		}
		return m.get(ctx, p.VM)
	})

	rpc.Register(reg, with(change("vm.exec", "Run a command in a VM as admin and return its output."),
		"Runs over SSH, outside the desktop session. Use open to launch apps on the desktop. A timeout can leave the command running in the guest. For long work, start it in the background with its output in a file.",
		rpc.Example{Title: "Read the version", Params: execParams{VM: "try-273", Argv: []string{"/usr/bin/sw_vers", "-productVersion"}}, Result: execResult{Stdout: "27.3\n"}},
	), func(ctx context.Context, p execParams) (execResult, error) {
		if len(p.Argv) == 0 || p.Argv[0] == "" {
			return execResult{}, rpc.NewError(rpc.CodeBadRequest, "supply a program").WithField("argv")
		}
		if p.TimeoutSeconds == 0 {
			p.TimeoutSeconds = 60
		}
		if p.TimeoutSeconds < 1 || p.TimeoutSeconds > 3600 {
			return execResult{}, rpc.NewError(rpc.CodeBadRequest, "use 1 to 3600").WithField("timeout_seconds")
		}
		g, err := m.guest(ctx, p.VM)
		if err != nil {
			return execResult{}, err
		}
		ctx, cancel := context.WithTimeout(ctx, time.Duration(p.TimeoutSeconds)*time.Second)
		defer cancel()
		out, err := g.run(ctx, command{argv: p.Argv, stdin: []byte(p.Stdin)})
		if err != nil {
			return execResult{}, err
		}
		text := func(b []byte) string { return strings.ToValidUTF8(string(b), "\uFFFD") }
		return execResult{ExitCode: out.code, Stdout: text(out.stdout), Stderr: text(out.stderr), StdoutTruncated: out.stdoutTruncated, StderrTruncated: out.stderrTruncated}, nil
	})

	rpc.Register(reg, with(change("vm.write", "Write a file in a VM, in chunks of up to 512 KiB."),
		"Send large files in order, using each reply's size as the next offset. After a lost reply, repeat the chunk. If it had already arrived, the error gives the offset to continue from.",
		rpc.Example{Title: "Write a small file", Params: writeParams{VM: "try-273", Path: "note.txt", Data: []byte("hello\n")}, Result: writeResult{6}},
	), func(ctx context.Context, p writeParams) (writeResult, error) {
		if err := checkFile(p.Path, p.Offset); err != nil {
			return writeResult{}, err
		}
		if len(p.Data) > chunkLimit {
			return writeResult{}, rpc.NewError(rpc.CodeBadRequest, "send at most 512 KiB at a time").WithField("data")
		}
		g, err := m.guest(ctx, p.VM)
		if err != nil {
			return writeResult{}, err
		}
		size, err := write(ctx, g, p.Path, p.Offset, p.Data)
		return writeResult{size}, err
	})

	rpc.Register(reg, with(read("vm.read", "Read a file from a VM, in chunks of up to 512 KiB."), "",
		rpc.Example{Title: "Read a small file", Params: readParams{VM: "try-273", Path: "note.txt"}, Result: readResult{[]byte("hello\n"), 6}},
	), func(ctx context.Context, p readParams) (readResult, error) {
		if err := checkFile(p.Path, p.Offset); err != nil {
			return readResult{}, err
		}
		g, err := m.guest(ctx, p.VM)
		if err != nil {
			return readResult{}, err
		}
		data, size, err := readFile(ctx, g, p.Path, p.Offset)
		if data == nil {
			data = []byte{}
		}
		return readResult{data, size}, err
	})

	rpc.Register(reg, with(read("vm.screenshot", "Capture a VM's screen."), "",
		rpc.Example{Title: "Look at the desktop", Params: nameParams{"try-273"}, Result: screenshot{JPEG: []byte{0xff, 0xd8}, Width: 1440, Height: 900}},
	), func(ctx context.Context, p nameParams) (screenshot, error) {
		shot, err := m.use(ctx, p.VM, nil, true)
		if err != nil {
			return screenshot{}, err
		}
		return *shot, nil
	})

	x, y := 720, 450
	rpc.Register(reg, with(change("vm.input", "Click and type in a VM, including in permission prompts and System Settings."),
		"Input arrives as if from a person at the VM, so it needs no permission in the guest. Scroll with page_down or by dragging a scroll bar.",
		rpc.Example{Title: "Click, then look", Params: inputParams{VM: "try-273", Actions: []action{{Kind: click, X: &x, Y: &y}, {Kind: wait, Seconds: 1}}, Screenshot: true}},
		rpc.Example{Title: "Open an app", Params: inputParams{VM: "try-273", Actions: []action{{Kind: pressKey, Key: "cmd+space"}, {Kind: wait, Seconds: 1}, {Kind: typeText, Text: "Terminal\n"}}}, Result: inputResult{}},
	), func(ctx context.Context, p inputParams) (inputResult, error) {
		if len(p.Actions) == 0 || len(p.Actions) > maxActions {
			return inputResult{}, rpc.NewError(rpc.CodeBadRequest, "supply 1 to 50 actions").WithField("actions")
		}
		list, err := events(p.Actions)
		if err != nil {
			return inputResult{}, err
		}
		shot, err := m.use(ctx, p.VM, list, p.Screenshot)
		return inputResult{shot}, err
	})

	rpc.Register(reg, with(change("vm.delete", "Stop a VM and delete it with its disk."), "",
		rpc.Example{Title: "Clean up", Params: nameParams{"try-273"}, Result: deleted{"try-273"}},
	), func(ctx context.Context, p nameParams) (deleted, error) {
		return deleted{p.VM}, m.delete(ctx, p.VM)
	})

	rpc.Register(reg, with(change("vm.delete_image", "Delete a saved or downloaded image. VMs made from it keep working."), "",
		rpc.Example{Title: "Free its space", Params: imageParams{Image: "app-installed"}, Result: deleted{"app-installed"}},
	), func(ctx context.Context, p imageParams) (deleted, error) {
		return deleted{p.Image + p.MacOS}, m.deleteImage(ctx, p)
	})
}

func checkFile(path string, offset int64) error {
	if path == "" || strings.HasPrefix(path, "-") || strings.ContainsRune(path, 0) {
		return rpc.NewError(rpc.CodeBadRequest, "supply a file path").WithField("path")
	}
	if offset < 0 || offset > math.MaxInt64-chunkLimit {
		return rpc.NewError(rpc.CodeBadRequest, "must be zero or more").WithField("offset")
	}
	return nil
}
