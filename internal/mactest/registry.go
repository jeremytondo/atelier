package mactest

import (
	"context"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/jeremytondo/atelier/internal/integrations/gh"
	"github.com/jeremytondo/atelier/internal/integrations/github"
)

const repository = "jeremytondo/atelier-macos-27"
const imagePrefix = "ghcr.io/" + repository + "@sha256:"

// Tart 2.43.0 follows the registry's Bearer challenge. Verify the exact
// private manifest endpoint before reading any credentials. Tart makes
// its own subsequent HTTPS requests, so GHCR itself remains trusted.
func (h *host) challenge(ctx context.Context, image string) bool {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	url := "https://ghcr.io/v2/" + repository + "/manifests/sha256:" + strings.TrimPrefix(image, imagePrefix)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil || h.transport == nil {
		return false
	}
	req.Header.Set("Accept", "application/vnd.oci.image.manifest.v1+json")
	resp, err := h.transport.RoundTrip(req) // No redirects, cookies or proxy from the environment.
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	headers := resp.Header.Values("WWW-Authenticate")
	if resp.StatusCode != http.StatusUnauthorized || len(headers) != 1 {
		return false
	}
	scheme, raw, _ := strings.Cut(headers[0], " ")
	if !strings.EqualFold(scheme, "Bearer") {
		return false
	}
	want := map[string]string{
		"realm": `"https://ghcr.io/token"`, "service": `"ghcr.io"`,
		"scope": `"repository:` + repository + `:pull"`,
	}
	for _, part := range strings.Split(raw, ",") {
		key, value, ok := strings.Cut(strings.TrimSpace(part), "=")
		if !ok || value == "" || want[key] != value {
			return false
		}
		delete(want, key)
	}
	return len(want) == 0
}

func ownedDir(path string) bool { return ownedDirStat(path) != nil }

func ownedDirStat(path string) *syscall.Stat_t {
	st, err := os.Lstat(path)
	if err != nil || !st.IsDir() || st.Mode().Perm()&0022 != 0 {
		return nil
	}
	stat, ok := st.Sys().(*syscall.Stat_t)
	if !ok || int(stat.Uid) != os.Geteuid() {
		return nil
	}
	return stat
}

// Use the installed gh binary directly. Running a shim could load project
// configuration or inject a different account. Never consult PATH.
func (h *host) ghBinary() string {
	const install = ".local/share/mise/installs/gh"
	root, err := filepath.EvalSymlinks(filepath.Join(h.home, install))
	if err != nil || !strings.HasSuffix(root, "/"+install) {
		return ""
	}
	// An isolated service home may link to the owner's provisioned mise
	// tree. Check the resolved installation all the way up to its owner.
	home := strings.TrimSuffix(root, "/"+install)
	for dir := root; ; dir = filepath.Dir(dir) {
		if !ownedDir(dir) {
			return ""
		}
		if dir == home || dir == "/" {
			break
		}
	}
	version, err := filepath.EvalSymlinks(filepath.Join(root, "latest"))
	if err != nil || filepath.Dir(version) != root || !ownedDir(version) {
		return ""
	}
	for _, pattern := range []string{"gh", "bin/gh", "gh_*/bin/gh"} {
		files, _ := filepath.Glob(filepath.Join(version, pattern))
		if len(files) != 1 {
			continue
		}
		path := files[0]
		if !strings.HasPrefix(path, version+"/") {
			return ""
		}
		for dir := filepath.Dir(path); dir != version; dir = filepath.Dir(dir) {
			if !ownedDir(dir) {
				return ""
			}
		}
		st, err := os.Lstat(path)
		if err == nil && regular(st) && st.Mode().Perm()&0022 == 0 && st.Mode().Perm()&0100 != 0 {
			return path
		}
	}
	return ""
}

const systemPath = "PATH=/usr/bin:/bin:/usr/sbin:/sbin"

var loginName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9-]{0,38}$`)
var tokenValue = regexp.MustCompile(`^[A-Za-z0-9_.-]{8,512}$`)

// Neither stdout nor stderr from either program belongs in a job.
func (h *host) savedLogin(ctx context.Context) (string, string) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	bin := h.ghBinary()
	if bin == "" {
		return "", ""
	}
	query := func(args ...string) string {
		cmd := exec.CommandContext(ctx, bin, args...)
		cmd.Dir = h.home
		cmd.Env = []string{systemPath, "HOME=" + h.home, "GH_PROMPT_DISABLED=1", "GH_NO_UPDATE_NOTIFIER=1", "NO_COLOR=1"}
		cmd.WaitDelay = time.Second
		var out output
		cmd.Stdout = &out
		if cmd.Run() != nil || ctx.Err() != nil || out.buf.Len() > 65536 {
			return ""
		}
		return strings.TrimSpace(out.buf.String())
	}
	raw := query("api", "--hostname", gh.Host, "--include", "--jq", ".login", "user")
	headers, login, ok := strings.Cut(strings.ReplaceAll(raw, "\r\n", "\n"), "\n\n")
	status, _, _ := strings.Cut(headers, "\n")
	fields := strings.Fields(status)
	scopes, reported := gh.ParseScopes(headers)
	if !ok || len(fields) < 2 || !strings.HasPrefix(fields[0], "HTTP/") || fields[1] != "200" || !loginName.MatchString(login) || !reported || slices.Contains(github.Missing(scopes), "read:packages") {
		return "", ""
	}
	token := query("auth", "token", "--hostname", gh.Host, "--user", login)
	if !tokenValue.MatchString(token) {
		return "", ""
	}
	return login, token
}
