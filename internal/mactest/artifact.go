package mactest

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"regexp"
	"strconv"

	"golang.org/x/sys/unix"
)

type artifact struct {
	Basename string `json:"basename" doc:"Single .zip filename, up to 128 ASCII characters. Maximum file size 64 MiB."`
	SHA256   string `json:"sha256" doc:"Expected ZIP SHA-256 in lowercase hexadecimal."`
	AppName  string `json:"app_name" doc:"Top-level .app directory name, up to 128 ASCII characters."`
	TeamID   string `json:"team_id" doc:"Developer ID Application team, ten uppercase letters or digits."`
	BundleID string `json:"bundle_id" doc:"Exact dotted bundle identifier, up to 200 characters."`
	Version  string `json:"version" doc:"CFBundleShortVersionString, up to 64 characters starting with a digit."`
	Build    string `json:"build" doc:"CFBundleVersion, up to 64 characters starting with a digit."`
}

const maxZIP = 64 << 20
const chunkSize = 2 << 20

var (
	zipName     = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._ -]{0,123}\.zip$`)
	appName     = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._ -]{0,123}\.app$`)
	digest      = regexp.MustCompile(`^[0-9a-f]{64}$`)
	teamID      = regexp.MustCompile(`^[A-Z0-9]{10}$`)
	bundleID    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]*(\.[A-Za-z0-9][A-Za-z0-9-]*)+$`)
	versionPart = regexp.MustCompile(`^[0-9][A-Za-z0-9.+_-]{0,63}$`)
)

func (a *artifact) valid() bool {
	return zipName.MatchString(a.Basename) && appName.MatchString(a.AppName) && digest.MatchString(a.SHA256) &&
		teamID.MatchString(a.TeamID) && len(a.BundleID) <= 200 && bundleID.MatchString(a.BundleID) &&
		versionPart.MatchString(a.Version) && versionPart.MatchString(a.Build)
}

// Resolve one component at a time without following links. Snapshot the
// bounded, verified bytes once so a replacement cannot change the upload.
func (a *artifact) read(home string) []byte {
	const flags = unix.O_RDONLY | unix.O_CLOEXEC | unix.O_NOFOLLOW | unix.O_NONBLOCK
	dir, err := unix.Open(home, flags|unix.O_DIRECTORY, 0)
	if err != nil {
		return nil
	}
	for _, name := range []string{"atelier-mac-test", "apps"} {
		next, err := unix.Openat(dir, name, flags|unix.O_DIRECTORY, 0)
		unix.Close(dir)
		if err != nil {
			return nil
		}
		dir = next
	}
	defer unix.Close(dir)
	var st unix.Stat_t
	if unix.Fstatat(dir, a.Basename, &st, unix.AT_SYMLINK_NOFOLLOW) != nil || st.Mode&unix.S_IFMT != unix.S_IFREG || st.Nlink != 1 {
		return nil
	}
	fd, err := unix.Openat(dir, a.Basename, flags|unix.O_NOCTTY, 0)
	if err != nil {
		return nil
	}
	f := os.NewFile(uintptr(fd), a.Basename)
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !regular(info) || info.Size() < 1 || info.Size() > maxZIP {
		return nil
	}
	data := make([]byte, info.Size())
	if _, err := io.ReadFull(f, data); err != nil {
		return nil
	}
	if _, err := f.Read(make([]byte, 1)); err != io.EOF {
		return nil
	}
	sum := sha256.Sum256(data)
	if hex.EncodeToString(sum[:]) != a.SHA256 {
		return nil
	}
	return data
}

// Everything below runs in the offline guest. Destroying the owned clone
// discards both the ZIP and the extracted tree, even on a failed check.
func (w *workspace) assess(ctx context.Context, a *artifact, data []byte, check func(string, func() bool) bool, r *result) bool {
	guest := func(args ...string) (string, bool) { return w.call(ctx, append([]string{"exec", "probe"}, args...)...) }
	dir := "/private/tmp/atelier-" + rand.Text()
	zip := dir + "/app.zip"
	app := dir + "/unpacked/" + a.AppName
	plist := app + "/Contents/Info.plist"
	if !check("guest_transfer", func() bool {
		if _, ok := guest("/bin/mkdir", "-m", "700", dir); !ok {
			return false
		}
		// Large stdin streams can be truncated by the guest agent. Never
		// replay a write. Verify the entire file before allowing extraction.
		for off := 0; off < len(data); off += chunkSize {
			chunk := data[off:min(off+chunkSize, len(data))]
			_, code := w.execute(ctx, chunk, "exec", "-i", "probe", "/bin/dd", "of="+zip, "bs="+strconv.Itoa(chunkSize), "seek="+strconv.Itoa(off/chunkSize), "conv=notrunc")
			if code != 0 {
				return false
			}
		}
		return true
	}) {
		return false
	}
	if !check("guest_sha256", func() bool {
		out, ok := guest("/usr/bin/shasum", "-a", "256", zip)
		return ok && out == a.SHA256+"  "+zip
	}) {
		return false
	}
	if !check("extract_app", func() bool {
		if _, ok := guest("/usr/bin/ditto", "-x", "-k", zip, dir+"/unpacked"); !ok {
			return false
		}
		path, ok := guest("/usr/bin/realpath", plist)
		return ok && path == plist
	}) {
		return false
	}
	if !check("developer_id_signature", func() bool {
		req := `anchor apple generic and identifier "` + a.BundleID + `" and certificate leaf[subject.OU] = "` + a.TeamID + `" and certificate 1[field.1.2.840.113635.100.6.2.6] exists and certificate leaf[field.1.2.840.113635.100.6.1.13] exists`
		_, ok := guest("/usr/bin/codesign", "--verify", "--deep", "--strict", "-R="+req, app)
		return ok
	}) {
		return false
	}
	if !check("bundle_identity", func() bool {
		matches := func(key, want string) bool {
			got, code := w.execute(ctx, nil, "exec", "probe", "/usr/bin/plutil", "-extract", key, "raw", "-o", "-", plist)
			return code == 0 && got == want+"\n"
		}
		return matches("CFBundleIdentifier", a.BundleID) && matches("CFBundleShortVersionString", a.Version) && matches("CFBundleVersion", a.Build)
	}) {
		return false
	}
	r.VerifiedArtifact = a
	return check("gatekeeper_execute", func() bool {
		// A rejected app can still print "source=Notarized Developer ID".
		_, code := w.execute(ctx, nil, "exec", "probe", "/usr/sbin/spctl", "--assess", "--type", "execute", "-vv", app)
		switch code {
		case 0:
			r.DeveloperIDAssessment = "accepted"
		case 3:
			r.DeveloperIDAssessment = "rejected"
		default:
			r.DeveloperIDAssessment = "error"
		}
		return code == 0
	})
}
