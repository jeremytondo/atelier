package mactest

import (
	"context"
	"os/exec"
	"os/user"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// Tart 2.43.0 uses URLSessionConfiguration.default, which opens the
// system user cache even with an isolated HOME and CFFIXED_USER_HOME.
// Foundation also needs its own temporary items for atomic file writes.
const pullProfile = `(version 1)
(allow default)
(deny file-write*)
(allow file-write* (subpath (param "STAGE")) (literal "/dev/null") (prefix (param "NSIRD_PREFIX")))
(deny file-read* file-write*
  (subpath (param "CLIENT_LIBRARY"))
  (subpath (param "TART_USER_CACHE"))
  (subpath (param "TART_LIB_CACHE"))
  (subpath (param "TART_HTTPSTORAGE"))
  (literal (param "TART_COOKIES"))
  (regex #"/com\.github\.cirruslabs\.tart/Cache\.db(-wal|-shm|-journal)?$"))`

const sandboxExec = "/usr/bin/sandbox-exec"

func pullSandbox(ctx context.Context, stage string) []string {
	if runtime.GOOS != "darwin" {
		return nil
	}
	if _, err := exec.LookPath(sandboxExec); err != nil {
		return nil
	}
	// The account's Library can be outside an isolated service HOME.
	account, err := user.Current()
	if err != nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	getconf := func(name string) string {
		cmd := exec.CommandContext(ctx, "/usr/bin/getconf", name)
		cmd.Env = []string{systemPath}
		cmd.Dir = "/"
		var out output
		cmd.Stdout = &out
		if cmd.Run() != nil || ctx.Err() != nil {
			return ""
		}
		return strings.TrimSuffix(out.buf.String(), "\n")
	}
	tmp := getconf("DARWIN_USER_TEMP_DIR")
	cache := getconf("DARWIN_USER_CACHE_DIR")
	return sandboxArgs(stage, tmp, cache, account.HomeDir)
}

func sandboxArgs(stage, tmp, cache, home string) []string {
	for _, path := range []*string{&stage, &tmp, &cache, &home} {
		if !filepath.IsAbs(*path) || strings.ContainsAny(*path, "\r\n") {
			return nil
		}
		resolved, err := filepath.EvalSymlinks(*path)
		if err != nil || resolved == "/" || !ownedDir(resolved) {
			return nil
		}
		*path = resolved
	}
	if filepath.Base(stage) != "atelier-pull" || filepath.Base(tmp) != "T" || filepath.Base(cache) != "C" || filepath.Dir(tmp) != filepath.Dir(cache) {
		return nil
	}
	items := filepath.Join(tmp, "TemporaryItems")
	// The profile allows Foundation to create NSIRD_tart_ entries only.
	// It cannot create the parent directory.
	if st := ownedDirStat(items); st == nil || st.Mode&0300 != 0300 || unix.Access(items, unix.W_OK|unix.X_OK) != nil {
		return nil
	}
	const bundle = "com.github.cirruslabs.tart"
	httpStorage := filepath.Join(home, "Library/HTTPStorages", bundle)
	return []string{sandboxExec,
		"-D", "STAGE=" + stage,
		"-D", "NSIRD_PREFIX=" + filepath.Join(items, "NSIRD_tart_"),
		"-D", "TART_USER_CACHE=" + filepath.Join(cache, bundle),
		"-D", "TART_LIB_CACHE=" + filepath.Join(home, "Library/Caches", bundle),
		"-D", "TART_HTTPSTORAGE=" + httpStorage,
		"-D", "TART_COOKIES=" + httpStorage + ".binarycookies",
		"-D", "CLIENT_LIBRARY=" + filepath.Join(stage, "client/Library"),
		"-p", pullProfile,
	}
}
