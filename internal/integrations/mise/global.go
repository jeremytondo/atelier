package mise

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// GlobalEnv keeps mise's skill records consistent across working directories.
// mise 2026.12.8 keys them by config path. On systems with /home -> /var/home,
// a global upgrade re-execs from / and can prune skills fetched from home.
// Match the physical home path without changing HOME or custom config roots.
func GlobalEnv(home string) []string {
	if !filepath.IsAbs(home) || os.Getenv("MISE_CONFIG_DIR") != "" {
		return nil
	}
	if xdg := os.Getenv("XDG_CONFIG_HOME"); xdg != "" && xdg != filepath.Join(home, ".config") {
		return nil
	}
	physical, err := filepath.EvalSymlinks(home)
	if err != nil || physical == filepath.Clean(home) {
		return nil
	}
	return []string{"MISE_CONFIG_DIR=" + filepath.Join(physical, ".config", "mise")}
}

// Version is a global configuration request and the version serving it.
// A missing install still has a request and can appear in mise outdated.
type Version struct {
	Name      string `json:"name"`
	Requested string `json:"requested"`
	Current   string `json:"current,omitempty" doc:"The active installed version. Absent when the requested tool is missing."`
}

func GlobalArgs(dir string) []string {
	return append(inDir(dir), "ls", "--global", "--json")
}

// ParseGlobal reads the object form of mise ls --global --json. Only the
// selected tools need usable version records. Without selectors, read all.
// The version in a missing row is a resolution, not an installed version.
func ParseGlobal(data []byte, selectors []string) ([]Version, error) {
	var byName map[string]json.RawMessage
	if err := json.Unmarshal(data, &byName); err != nil || byName == nil {
		return nil, fmt.Errorf("expected an object from mise ls --global --json")
	}
	if len(selectors) > 0 {
		selected := make(map[string]json.RawMessage, len(selectors))
		for _, name := range selectors {
			// A backend name can itself contain @. Prefer the longest
			// configured name, leaving exact request matching to the caller.
			for {
				if rows, ok := byName[name]; ok {
					selected[name] = rows
					break
				}
				i := strings.LastIndexByte(name, '@')
				if i < 0 {
					break
				}
				name = name[:i]
			}
		}
		byName = selected
	}
	type globalVersion struct {
		Version   string `json:"version"`
		Requested string `json:"requested_version"`
		Installed *bool  `json:"installed"`
		Active    bool   `json:"active"`
	}
	versions := []Version{}
	for _, name := range slices.Sorted(maps.Keys(byName)) {
		var rows []globalVersion
		if name == "" || json.Unmarshal(byName[name], &rows) != nil || len(rows) == 0 {
			return nil, fmt.Errorf("missing global request for %q from mise ls", name)
		}
		for _, row := range rows {
			if row.Requested == "" || row.Installed == nil || (*row.Installed && (!row.Active || row.Version == "")) {
				return nil, fmt.Errorf("incomplete global version for %q from mise ls", name)
			}
			v := Version{Name: name, Requested: row.Requested}
			if *row.Installed {
				v.Current = row.Version
			}
			versions = append(versions, v)
		}
	}
	return versions, nil
}
