package mise

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
)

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

// ParseGlobal reads the unfiltered object form of mise ls --global --json.
// The version in a missing row is a resolution, not an installed version.
func ParseGlobal(data []byte) ([]Version, error) {
	var byName map[string][]struct {
		Version   string `json:"version"`
		Requested string `json:"requested_version"`
		Installed *bool  `json:"installed"`
		Active    bool   `json:"active"`
	}
	if err := json.Unmarshal(data, &byName); err != nil || byName == nil {
		return nil, fmt.Errorf("expected an object from mise ls --global --json")
	}
	versions := []Version{}
	for _, name := range slices.Sorted(maps.Keys(byName)) {
		if name == "" || len(byName[name]) == 0 {
			return nil, fmt.Errorf("missing global request for %q from mise ls", name)
		}
		for _, row := range byName[name] {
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
