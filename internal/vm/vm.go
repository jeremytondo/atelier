// Package vm runs throwaway macOS VMs that agents fully control.
//
// These guests hold no personal accounts or data, so there is no approval
// step: a caller may run anything and grant any permission inside one.
// mac_test remains the strict path for testing an app that isn't trusted.
package vm

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jeremytondo/atelier/internal/job"
	"github.com/jeremytondo/atelier/internal/rpc"
)

const (
	// macOS refuses a third macOS guest, whoever started the others.
	maxRunning      = 2
	defaultLifetime = 24 * time.Hour
	maxLifetime     = 7 * 24 * time.Hour
	defaultMemory   = 4096
	defaultCPUs     = 4
	hostMemory      = 4096 // MiB left for the Mac itself.

	// A public image unpacks to about 36 GB. A clone shares its image's
	// blocks, so it only needs room for what the guest writes.
	pullSpace  = 45 << 30
	cloneSpace = 12 << 30

	maxUnused = 14 * 24 * time.Hour

	cleanupTimeout = 40 * time.Second
)

// Saved images and VMs share Tart's local namespace.
const imagePrefix = "image-"

var (
	validName  = regexp.MustCompile(`^[a-z][a-z0-9-]{0,23}$`)
	validMacOS = regexp.MustCompile(`^(\d{2})\.\d{1,2}(\.\d{1,2})?$`)
	releases   = map[string]string{"15": "sequoia", "26": "tahoe", "27": "golden-gate"}
)

type network string

const (
	standard network = "standard"
	offline  network = "offline"
)

func (network) JSONSchema() *rpc.Schema {
	return &rpc.Schema{Type: "string", Enum: []string{string(standard), string(offline)}}
}

type state string

const (
	creating state = "creating"
	running  state = "running"
	stopped  state = "stopped"
)

func (state) JSONSchema() *rpc.Schema {
	return &rpc.Schema{Type: "string", Enum: []string{string(creating), string(running), string(stopped)}}
}

func validVM(name string) bool {
	return validName.MatchString(name) && !strings.HasPrefix(name, imagePrefix)
}

// VM is both the saved record and the reply. State is only authoritative in
// the record while the VM is being created. Afterwards Tart is asked.
type VM struct {
	Name      string    `json:"name"`
	State     state     `json:"state" doc:"creating until its first boot succeeds. A guest that shuts itself down is stopped."`
	Busy      string    `json:"busy,omitempty" doc:"Lifecycle operation in progress."`
	Source    string    `json:"source" doc:"macOS version or saved image it was created from."`
	MacOS     string    `json:"macos,omitempty" doc:"Version the guest reported at its last boot."`
	Network   network   `json:"network"`
	MemoryMB  int       `json:"memory_mb"`
	CPUs      int       `json:"cpus"`
	CreatedAt time.Time `json:"created_at"`
	ExpiresAt time.Time `json:"expires_at" doc:"When Atelier deletes this VM. See vm.extend."`
}

func (v VM) HistoryResult() any { return v }

// Image can be cloned instantly. Exactly one of Name and MacOS selects it.
type Image struct {
	Name    string    `json:"image,omitempty" doc:"Saved image name, for vm.create image."`
	MacOS   string    `json:"macos,omitempty" doc:"Downloaded public image, for vm.create macos."`
	Source  string    `json:"source,omitempty" doc:"What the saved VM was created from."`
	Guest   string    `json:"guest_macos,omitempty" doc:"Version the saved guest last reported."`
	SavedAt time.Time `json:"saved_at,omitzero"`
}

func (i Image) HistoryResult() any { return i }

type manager struct {
	home      string // Atelier's own TART_HOME. Nothing outside it is touched.
	tart      string
	supported bool
	log       *slog.Logger
	now       func() time.Time
	memory    func() int               // Physical memory in MiB.
	space     func(path string) uint64 // Free bytes.
	connect   func(ip string) guest    // Reaches a booted guest.
	dial      dialer                   // Reaches its screen.
	bootLimit time.Duration
	poll      time.Duration

	mu   sync.Mutex
	busy map[string]string
	// How many creates need each image, so that none is deleted under them.
	sources map[string]int
	// Reservations for VMs that are booting. Tart doesn't list them yet.
	booting map[string]VM
	screens map[string]*screen
}

func (m *manager) ready() *rpc.Error {
	if !m.supported {
		return rpc.NewError(rpc.CodeNotSupported, "requires an Apple silicon Mac")
	}
	if st, err := os.Stat(m.tart); err != nil || !st.Mode().IsRegular() {
		return rpc.NewError(rpc.CodeUnavailable, "install Tart "+tartVersion+" with mise")
	}
	return nil
}

func (m *manager) recordPath(name string) string {
	return filepath.Join(m.home, "records", name+".json")
}

func (m *manager) save(name string, v any) error {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	path := m.recordPath(name)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func (m *manager) record(name string) (VM, error) {
	var v VM
	if !validVM(name) {
		return v, rpc.NewError(rpc.CodeBadRequest, "not a VM name. See vm.list").WithField("vm")
	}
	data, err := os.ReadFile(m.recordPath(name))
	if errors.Is(err, fs.ErrNotExist) {
		return v, rpc.Errorf(rpc.CodeNotFound, "no VM named %q. See vm.list", name).WithField("vm")
	}
	if err != nil {
		return v, err
	}
	return v, json.Unmarshal(data, &v)
}

// records returns every VM Atelier created, and the saved images.
func (m *manager) records() ([]VM, []Image, error) {
	files, err := filepath.Glob(filepath.Join(m.home, "records", "*.json"))
	if err != nil {
		return nil, nil, err
	}
	vms, images := []VM{}, []Image{}
	for _, file := range files {
		data, err := os.ReadFile(file)
		if errors.Is(err, fs.ErrNotExist) {
			continue // Deleted since the glob.
		}
		if err != nil {
			return nil, nil, err
		}
		if strings.HasPrefix(filepath.Base(file), imagePrefix) {
			var i Image
			if err := json.Unmarshal(data, &i); err != nil {
				return nil, nil, fmt.Errorf("%s: %w", file, err)
			}
			images = append(images, i)
			continue
		}
		var v VM
		if err := json.Unmarshal(data, &v); err != nil {
			return nil, nil, fmt.Errorf("%s: %w", file, err)
		}
		vms = append(vms, v)
	}
	return vms, images, nil
}

type listing struct {
	VMs    []VM    `json:"vms"`
	Images []Image `json:"images" doc:"Ready to clone without a download."`
	Slots  int     `json:"free_slots" doc:"How many more VMs Atelier can run. Guests started outside vm.* also count towards the two macOS allows, but aren't seen here."`
}

func (m *manager) list(ctx context.Context) (listing, error) {
	vms, images, err := m.records()
	if err != nil {
		return listing{}, err
	}
	local, err := m.tartList(ctx)
	if err != nil {
		return listing{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	active := maps.Clone(m.booting)
	for i := range vms {
		v := &vms[i]
		v.resolve(local)
		v.Busy = m.busy[v.Name]
		if v.State == running {
			active[v.Name] = *v
		}
	}
	for _, t := range local {
		if version, ok := publicVersion(t.Name); ok && t.Source == "OCI" {
			images = append(images, Image{MacOS: version})
		}
	}
	return listing{VMs: vms, Images: images, Slots: max(0, maxRunning-len(active))}, nil
}

func (v *VM) resolve(local []tartVM) {
	if v.State == creating {
		return
	}
	v.State = stopped
	for _, t := range local {
		if t.Source == "local" && t.Name == v.Name && t.State == "running" {
			v.State = running
		}
	}
}

// get returns name's record with its live state.
func (m *manager) get(ctx context.Context, name string) (VM, error) {
	v, err := m.record(name)
	if err != nil {
		return v, err
	}
	local, err := m.tartList(ctx)
	if err != nil {
		return v, err
	}
	v.resolve(local)
	return v, nil
}

// claim keeps lifecycle operations on one VM or image from overlapping.
func (m *manager) claim(name, op string) (release func(), err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if current := m.busy[name]; current != "" {
		return nil, rpc.Errorf(rpc.CodeUnavailable, "%s is busy (%s). Wait for that job first", strings.TrimPrefix(name, imagePrefix), current)
	}
	if m.sources[name] > 0 {
		return nil, rpc.Errorf(rpc.CodeUnavailable, "a VM is being created from %s. Wait for that job first", strings.TrimPrefix(name, imagePrefix))
	}
	m.busy[name] = op
	return func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		delete(m.busy, name)
	}, nil
}

// hold keeps an image from being deleted until release. Any number of creates
// can share it.
func (m *manager) hold(source string) (release func(), err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if current := m.busy[source]; current != "" {
		return nil, rpc.Errorf(rpc.CodeUnavailable, "%s is busy (%s). Try again shortly", strings.TrimPrefix(source, imagePrefix), current)
	}
	m.sources[source]++
	return func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		m.sources[source]--
	}, nil
}

// reserve holds a slot and memory for v until release, by which time Tart
// lists it as running or the boot has failed.
func (m *manager) reserve(ctx context.Context, v VM) (release func(), err error) {
	vms, _, err := m.records()
	if err != nil {
		return nil, err
	}
	local, err := m.tartList(ctx)
	if err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	active := maps.Clone(m.booting)
	for _, other := range vms {
		if other.resolve(local); other.State == running {
			active[other.Name] = other
		}
	}
	delete(active, v.Name)
	if len(active) >= maxRunning {
		names := slices.Sorted(maps.Keys(active))
		return nil, rpc.Errorf(rpc.CodeUnavailable, "macOS allows %d running guests. Stop or delete one of %s first", maxRunning, strings.Join(names, ", "))
	}
	used := v.MemoryMB
	for _, other := range active {
		used += other.MemoryMB
	}
	if limit := m.memory() - hostMemory; used > limit {
		return nil, rpc.Errorf(rpc.CodeUnavailable, "this Mac can give its VMs %d MiB in total, and this would need %d", limit, used).WithField("memory_mb")
	}
	m.booting[v.Name] = v
	return func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		delete(m.booting, v.Name)
	}, nil
}

func (m *manager) room(need uint64, purpose string) *rpc.Error {
	if free := m.space(m.home); free < need {
		return rpc.Errorf(rpc.CodeUnavailable, "%s needs %d GiB free and this Mac has %d. Delete VMs or images you no longer need. See vm.list", purpose, need>>30, free>>30)
	}
	return nil
}

func lifetime(s string) (time.Duration, *rpc.Error) {
	if s == "" {
		return defaultLifetime, nil
	}
	d, err := time.ParseDuration(s)
	if err != nil || d < time.Minute || d > maxLifetime {
		return 0, rpc.NewError(rpc.CodeBadRequest, "use a duration from 1m to 168h, such as 48h").WithField("lifetime")
	}
	return d, nil
}

func (m *manager) startCreate(ctx context.Context, jobs *job.Engine, p createParams) (job.Snapshot, error) {
	if err := m.ready(); err != nil {
		return job.Snapshot{}, err
	}
	v, source, err := m.plan(ctx, p)
	if err != nil {
		return job.Snapshot{}, err
	}
	unclaim, err := m.claim(v.Name, "creating")
	if err != nil {
		return job.Snapshot{}, err
	}
	letGo, err := m.hold(source)
	if err != nil {
		unclaim()
		return job.Snapshot{}, err
	}
	release := func() { letGo(); unclaim() }
	// Tart is asked too, because a failed create deletes what has its name.
	local, err := m.tartList(ctx)
	if err != nil {
		release()
		return job.Snapshot{}, err
	}
	_, err = os.Lstat(m.recordPath(v.Name))
	if err == nil || slices.ContainsFunc(local, func(t tartVM) bool { return t.Source == "local" && t.Name == v.Name }) {
		release()
		return job.Snapshot{}, rpc.Errorf(rpc.CodeRefused, "a VM named %q exists", v.Name).WithField("name")
	}
	free, err := m.reserve(ctx, v)
	if err != nil {
		release()
		return job.Snapshot{}, err
	}
	// The record precedes the VM, so an interrupted create is always found.
	if err := errors.Join(m.used(source), m.save(v.Name, v)); err != nil {
		free()
		release()
		return job.Snapshot{}, err
	}
	snap, err := jobs.StartRecorded("vm.create", v, func(ctx context.Context, j *job.Job) (any, error) {
		defer release()
		defer free()
		return m.create(ctx, j, v, source)
	})
	if err != nil {
		os.Remove(m.recordPath(v.Name))
		free()
		release()
	}
	return snap, err
}

// plan validates p and names what Tart should clone.
func (m *manager) plan(ctx context.Context, p createParams) (VM, string, error) {
	fail := func(field, msg string) (VM, string, error) {
		return VM{}, "", rpc.NewError(rpc.CodeBadRequest, msg).WithField(field)
	}
	if (p.MacOS == "") == (p.Image == "") {
		return fail("macos", "supply either macos or image")
	}
	life, err := lifetime(p.Lifetime)
	if err != nil {
		return VM{}, "", err
	}
	now := m.now().UTC().Truncate(time.Second)
	v := VM{Name: p.Name, State: creating, Network: p.Network, MemoryMB: p.MemoryMB, CPUs: p.CPUs, CreatedAt: now, ExpiresAt: now.Add(life)}
	if v.Name == "" {
		v.Name = "mac-" + strings.ToLower(rand.Text()[:6])
	}
	if !validVM(v.Name) {
		return fail("name", "use up to 24 lowercase letters, digits or hyphens, starting with a letter and not with image-")
	}
	if v.Network == "" {
		v.Network = standard
	}
	if v.MemoryMB == 0 {
		v.MemoryMB = defaultMemory
	}
	if v.MemoryMB < defaultMemory {
		return fail("memory_mb", "macOS guests need at least 4096")
	}
	if v.CPUs == 0 {
		v.CPUs = defaultCPUs
	}
	if v.CPUs < 2 || v.CPUs > 16 {
		return fail("cpus", "use 2 to 16")
	}
	if p.Image != "" {
		if !validName.MatchString(p.Image) {
			return fail("image", "use a saved image name from vm.list")
		}
		if _, err := os.Lstat(m.recordPath(imagePrefix + p.Image)); err != nil {
			return VM{}, "", rpc.Errorf(rpc.CodeNotFound, "no saved image named %q. See vm.list", p.Image).WithField("image")
		}
		v.Source = p.Image
		return v, imagePrefix + p.Image, nil
	}
	ref, ok := publicImage(p.MacOS)
	if !ok {
		return fail("macos", "use a version of macOS 15, 26 or 27, such as 27.3")
	}
	v.Source = p.MacOS
	return v, ref, nil
}

func (m *manager) create(ctx context.Context, j *job.Job, v VM, source string) (_ VM, err error) {
	defer func() {
		if err == nil {
			return
		}
		// Nothing useful is left of a VM that never booted. Cancellation
		// must not prevent its removal.
		clean, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
		defer cancel()
		if e := m.remove(clean, v.Name); e != nil {
			err = fmt.Errorf("%w. Cleanup also failed (%v). Use vm.delete on %s", err, e, v.Name)
		}
	}()
	if err := m.obtain(ctx, j, source); err != nil {
		return v, err
	}
	if err := m.room(cloneSpace, "A VM"); err != nil {
		return v, err
	}
	j.Progress("cloning", nil)
	if _, err := m.run(ctx, "clone", source, v.Name); err != nil {
		return v, err
	}
	args := []string{"set", v.Name, "--cpu", fmt.Sprint(v.CPUs), "--memory", fmt.Sprint(v.MemoryMB),
		"--display", "1440x900px", "--no-display-refit", "--random-mac"}
	if _, err := m.run(ctx, args...); err != nil {
		return v, err
	}
	return m.boot(ctx, j, v)
}

// obtain makes sure source is on disk, downloading a public image if not.
func (m *manager) obtain(ctx context.Context, j *job.Job, source string) error {
	version, public := publicVersion(source)
	if !public {
		return nil
	}
	local, err := m.tartList(ctx)
	if err != nil {
		return err
	}
	if slices.ContainsFunc(local, func(t tartVM) bool { return t.Source == "OCI" && t.Name == source }) {
		return nil
	}
	if err := m.room(pullSpace, "Downloading macOS "+version); err != nil {
		return err
	}
	j.Progress("downloading macOS "+version, nil)
	args := append(m.env(), m.tart, "pull", source)
	if err := j.Exec(ctx, "/usr/bin/env", append([]string{"-i"}, args...)...); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		// The error starts with the whole command line.
		_, reason, _ := strings.Cut(err.Error(), source+": ")
		return rpc.Errorf(rpc.CodeUnavailable, "could not download macOS %s. Check that this version is published: %s", version, reason)
	}
	return nil
}

func (m *manager) startBoot(ctx context.Context, jobs *job.Engine, name string) (job.Snapshot, error) {
	v, release, err := m.begin(ctx, name, "starting")
	if err != nil {
		return job.Snapshot{}, err
	}
	if v.State == running {
		release()
		return job.Snapshot{}, rpc.Errorf(rpc.CodeRefused, "%s is already running", name).WithField("vm")
	}
	free, err := m.reserve(ctx, v)
	if err != nil {
		release()
		return job.Snapshot{}, err
	}
	snap, err := jobs.StartRecorded("vm.start", v, func(ctx context.Context, j *job.Job) (any, error) {
		defer release()
		defer free()
		return m.boot(ctx, j, v)
	})
	if err != nil {
		free()
		release()
	}
	return snap, err
}

// begin claims an existing, fully created VM for a lifecycle operation.
func (m *manager) begin(ctx context.Context, name, op string) (VM, func(), error) {
	if err := m.ready(); err != nil {
		return VM{}, nil, err
	}
	release, err := m.claim(name, op)
	if err != nil {
		return VM{}, nil, err
	}
	v, err := m.get(ctx, name)
	if err == nil && v.State == creating {
		err = rpc.Errorf(rpc.CodeUnavailable, "%s was never fully created. Use vm.delete", name).WithField("vm")
	}
	if err != nil {
		release()
		return VM{}, nil, err
	}
	return v, release, nil
}

func (m *manager) startStop(ctx context.Context, jobs *job.Engine, name string) (job.Snapshot, error) {
	v, release, err := m.begin(ctx, name, "stopping")
	if err != nil {
		return job.Snapshot{}, err
	}
	snap, err := jobs.StartRecorded("vm.stop", v, func(ctx context.Context, j *job.Job) (any, error) {
		defer release()
		if err := m.shutdown(ctx, j, v); err != nil {
			return v, err
		}
		v.State = stopped
		return v, nil
	})
	if err != nil {
		release()
	}
	return snap, err
}

func (m *manager) startSave(ctx context.Context, jobs *job.Engine, p saveParams) (job.Snapshot, error) {
	if !validName.MatchString(p.Image) {
		return job.Snapshot{}, rpc.NewError(rpc.CodeBadRequest, "use up to 24 lowercase letters, digits or hyphens, starting with a letter").WithField("image")
	}
	v, release, err := m.begin(ctx, p.VM, "saving")
	if err != nil {
		return job.Snapshot{}, err
	}
	image := imagePrefix + p.Image
	releaseImage, err := m.claim(image, "saving")
	if err != nil {
		release()
		return job.Snapshot{}, err
	}
	free := func() {}
	done := func() { free(); releaseImage(); release() }
	if _, err := os.Lstat(m.recordPath(image)); err == nil {
		done()
		return job.Snapshot{}, rpc.Errorf(rpc.CodeRefused, "an image named %q exists. Choose another name or use vm.delete_image first", p.Image).WithField("image")
	}
	// Keep the VM's slot while it is down, so it can come back.
	if v.State == running {
		if free, err = m.reserve(ctx, v); err != nil {
			free = func() {}
			done()
			return job.Snapshot{}, err
		}
	}
	saved := Image{Name: p.Image, Source: v.Source, Guest: v.MacOS, SavedAt: m.now().UTC().Truncate(time.Second)}
	snap, err := jobs.StartRecorded("vm.save", saved, func(ctx context.Context, j *job.Job) (any, error) {
		defer done()
		return saved, m.snapshot(ctx, j, v, saved)
	})
	if err != nil {
		done()
	}
	return snap, err
}

func (m *manager) snapshot(ctx context.Context, j *job.Job, v VM, saved Image) error {
	if err := m.room(cloneSpace, "Saving an image"); err != nil {
		return err
	}
	image := imagePrefix + saved.Name
	if v.State == running {
		if err := m.shutdown(ctx, j, v); err != nil {
			return err
		}
	}
	j.Progress("saving", nil)
	// An interrupted save can leave a clone that has no record.
	err := m.remove(ctx, image)
	if err == nil {
		_, err = m.run(ctx, "clone", v.Name, image)
	}
	if err == nil {
		err = errors.Join(m.used(image), m.save(image, saved))
	}
	if err != nil {
		clean, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
		defer cancel()
		if e := m.remove(clean, image); e != nil {
			err = fmt.Errorf("%w. The partial image remains: %v", err, e)
		}
	}
	if v.State != running {
		return err
	}
	if _, e := m.boot(ctx, j, v); e != nil {
		return errors.Join(err, fmt.Errorf("restarting %s after the save: %w", v.Name, e))
	}
	return err
}

func (m *manager) extend(name string, d time.Duration) (VM, error) {
	release, err := m.claim(name, "extending")
	if err != nil {
		return VM{}, err
	}
	defer release()
	v, err := m.record(name)
	if err != nil {
		return v, err
	}
	v.ExpiresAt = m.now().UTC().Truncate(time.Second).Add(d)
	return v, m.save(name, v)
}

func (m *manager) delete(ctx context.Context, name string) error {
	if err := m.ready(); err != nil {
		return err
	}
	release, err := m.claim(name, "deleting")
	if err != nil {
		return err
	}
	defer release()
	if _, err := m.record(name); err != nil {
		return err
	}
	return m.remove(ctx, name)
}

func (m *manager) deleteImage(ctx context.Context, p imageParams) error {
	if err := m.ready(); err != nil {
		return err
	}
	if (p.Image == "") == (p.MacOS == "") {
		return rpc.NewError(rpc.CodeBadRequest, "supply either image or macos").WithField("image")
	}
	name := imagePrefix + p.Image
	if p.MacOS != "" {
		ref, ok := publicImage(p.MacOS)
		if !ok {
			return rpc.NewError(rpc.CodeBadRequest, "use a downloaded version from vm.list").WithField("macos")
		}
		name = ref
	} else if !validName.MatchString(p.Image) {
		return rpc.NewError(rpc.CodeBadRequest, "not an image name. See vm.list").WithField("image")
	}
	release, err := m.claim(name, "deleting")
	if err != nil {
		return err
	}
	defer release()
	if p.MacOS != "" {
		_, err := m.run(ctx, "delete", name)
		return err
	}
	if _, err := os.Lstat(m.recordPath(name)); err != nil {
		return rpc.Errorf(rpc.CodeNotFound, "no saved image named %q. See vm.list", p.Image).WithField("image")
	}
	return m.remove(ctx, name)
}

// remove deletes a VM or saved image from Atelier's own Tart home. The
// record goes last so a failure can be retried.
func (m *manager) remove(ctx context.Context, name string) error {
	local, err := m.tartList(ctx)
	if err != nil {
		return err
	}
	i := slices.IndexFunc(local, func(t tartVM) bool { return t.Source == "local" && t.Name == name })
	if i >= 0 {
		if local[i].State == "running" {
			if _, err := m.run(ctx, "stop", name, "--timeout", "5"); err != nil {
				return err
			}
		}
		if _, err := m.run(ctx, "delete", name); err != nil {
			return err
		}
	}
	m.dropScreen(name)
	os.Remove(m.logPath(name))
	if err := os.Remove(m.recordPath(name)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// sweep deletes expired VMs, and any left half created by a crash.
func (m *manager) sweep(ctx context.Context) {
	vms, _, err := m.records()
	if err != nil {
		m.log.Warn("reading VM records", "err", err)
		return
	}
	for _, v := range vms {
		if v.State != creating && m.now().Before(v.ExpiresAt) {
			continue
		}
		release, err := m.claim(v.Name, "deleting")
		if err != nil {
			continue // In use, including a create that is still running.
		}
		// Another operation may have finished since the records were read.
		if v, err = m.record(v.Name); err == nil && (v.State == creating || !m.now().Before(v.ExpiresAt)) {
			if err = m.remove(ctx, v.Name); err == nil {
				m.log.Info("deleted an expired or incomplete VM", "vm", v.Name)
			}
		}
		if err != nil && ctx.Err() == nil {
			m.log.Warn("deleting an expired or incomplete VM", "vm", v.Name, "err", err)
		}
		release()
	}
}

func (m *manager) usedPath(image string) string { return filepath.Join(m.home, "used", image) }

// used notes that an image, named as Tart's source, was needed just now. Tart
// keeps such dates too, but merely listing downloaded images resets them.
func (m *manager) used(source string) error {
	if version, public := publicVersion(source); public {
		source = version
	}
	path := m.usedPath(source)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		return err
	}
	return os.Chtimes(path, m.now(), m.now())
}

// prune deletes images that no VM has been created from for maxUnused. It
// reports whether it ran.
func (m *manager) prune(ctx context.Context) bool {
	l, err := m.list(ctx)
	if err != nil {
		m.log.Warn("listing images", "err", err)
		return false
	}
	for _, i := range l.Images {
		source := imagePrefix + i.Name
		if i.MacOS != "" {
			source, _ = publicImage(i.MacOS)
		}
		release, err := m.claim(source, "deleting")
		if err != nil {
			continue // In use.
		}
		// Read under the claim, so no create can start using it meanwhile.
		st, err := os.Stat(m.usedPath(cmp.Or(i.MacOS, source)))
		switch {
		case errors.Is(err, fs.ErrNotExist):
			err = m.used(source) // Its time starts now.
		case err == nil && m.now().Sub(st.ModTime()) > maxUnused:
			if i.MacOS != "" {
				_, err = m.run(ctx, "delete", source)
			} else {
				err = m.remove(ctx, source)
			}
			if err == nil {
				m.log.Info("deleted an unused image", "image", i.Name+i.MacOS)
			}
		}
		release()
		if err != nil && ctx.Err() == nil {
			m.log.Warn("checking for an unused image", "image", i.Name+i.MacOS, "err", err)
		}
	}
	return true
}
