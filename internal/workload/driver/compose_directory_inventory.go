package driver

import (
	"context"
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"

	"github.com/kongshan4219/stackpier/internal/remote"
)

// Before down, check the last attached project volumes. After down, inventory
// all surviving references and require project absence. In each case every
// Engine read, including identity, uses one channel with no replay or CLI fallback.
func (d *DockerComposeDriver) checkDirectoryInventory(ctx context.Context, target remote.Target, priv dockerPrivilege, dir string, volumes map[string]bool, project string) error {
	return d.checkDirectoryInventoryForPaths(ctx, target, priv, []string{dir}, volumes, project)
}

func (d *DockerComposeDriver) checkDirectoryInventoryForPaths(ctx context.Context, target remote.Target, priv dockerPrivilege, dirs []string, volumes map[string]bool, project string) error {
	return d.checkDirectoryInventoryWithScope(ctx, target, priv, dirs, volumes, project, project != "")
}

func (d *DockerComposeDriver) checkGlobalDirectoryInventoryForPaths(ctx context.Context, target remote.Target, priv dockerPrivilege, dirs []string, volumes map[string]bool) error {
	return d.checkDirectoryInventoryWithScope(ctx, target, priv, dirs, volumes, "", true)
}

func (d *DockerComposeDriver) checkDirectoryInventoryWithScope(ctx context.Context, target remote.Target, priv dockerPrivilege, dirs []string, volumes map[string]bool, project string, scanAll bool, owned ...string) error {
	if len(dirs) == 0 && project == "" {
		return nil
	}
	exec, ok := d.exec.(remote.DuplexExecutor)
	if !ok {
		return directoryReferencesUnknown()
	}
	sources := map[string]bool{}
	checked := directoryReferencesUnknown()
	err := exec.ExecDuplex(ctx, target, cLocaleCmd(priv.dockerEnv()+"docker system dial-stdio"), func(stream io.ReadWriter) error {
		s := directorySession{ctx: ctx, stream: stream, owned: owned}
		checked = s.inventory(priv.engine.ID, dirs, volumes, sources, project, scanAll)
		return checked
	})
	if checked != nil {
		return checked
	}
	if err != nil {
		return directoryReferencesUnknown()
	}
	if len(dirs) == 0 || len(sources) == 0 {
		return nil
	}
	return d.checkPhysicalDirectoryPathsForPaths(ctx, target, priv, dirs, slices.Sorted(maps.Keys(sources)))
}

type directorySession struct {
	owned  []string
	ctx    context.Context
	stream io.ReadWriter
	api    string
}

// Keep bodies and parser/transport diagnostics local. Even summary rows or
// a local driver's Options can include sensitive paths and credentials.
func (s directorySession) get(path string, limit int64, dst any) error {
	r, b, err := boundRequest(s.ctx, s.stream, http.MethodGet, s.api+path, limit)
	if err != nil || r.Close || r.StatusCode != http.StatusOK || json.Unmarshal(b, dst) != nil {
		return directoryReferencesUnknown()
	}
	return nil
}

var directoryAPIVersion = regexp.MustCompile(`^1\.[0-9]{1,3}$`)

func (s *directorySession) inventory(engineID string, dirs []string, volumes, sources map[string]bool, project string, scanAll bool) error {
	// This connection is read-only. Unlike a local-volume DELETE it needn't
	// pin 1.41: newer managers may return cluster volumes, rejected by inspect.
	var version struct{ ApiVersion boundString }
	if s.get("/version", 1<<20, &version) != nil || !directoryAPIVersion.MatchString(string(version.ApiVersion)) {
		return directoryReferencesUnknown()
	}
	s.api = "/v" + string(version.ApiVersion)
	var info struct{ ID boundString }
	if s.get("/info", 2<<20, &info) != nil || info.ID == "" || string(info.ID) != engineID {
		return directoryReferencesUnknown()
	}
	if len(dirs) > 0 {
		if scanAll {
			if err := s.containerSources(dirs, project, volumes, sources); err != nil {
				return err
			}
			if err := s.localVolumeNames(volumes); err != nil {
				return err
			}
		}
		for _, name := range slices.Sorted(maps.Keys(volumes)) {
			if err := s.volumeSources(dirs, name, volumes[name], sources); err != nil {
				return err
			}
		}
	}
	if project != "" {
		filter := "filters=" + url.QueryEscape(`{"label":["com.docker.compose.project=`+project+`"]}`) // namespace validated before Remove
		for _, path := range []string{"/containers/json?all=1&" + filter, "/networks?" + filter} {
			var rows []struct{}
			if err := s.get(path, 64<<10, &rows); err != nil || rows == nil {
				return directoryReferencesUnknown()
			}
			if len(rows) != 0 {
				return commandFailedError("verify managed project is absent", 1, "")
			}
		}
	}
	return nil
}

func (s directorySession) containerSources(dirs []string, project string, volumes, sources map[string]bool) error {
	return walkBoundContainerSummaries(s.ctx, s.stream, s.api, func(c boundContainerSummary) error {
		if slices.Contains(s.owned, c.ID) {
			return nil
		}
		if project != "" && c.Labels["com.docker.compose.project"] == project {
			return commandFailedError("verify managed project is absent", 1, "")
		}
		for _, m := range c.Mounts {
			switch m.Type {
			case "volume":
				if !inventoryVolumeName.MatchString(m.Name) {
					return directoryReferencesUnknown()
				}
				volumes[m.Name] = true
			case "image", "bind":
			case "tmpfs":
				if m.Source == "" || m.Source == "tmpfs" {
					continue
				}
			default:
				return directoryReferencesUnknown()
			}
			if err := noteDirectorySourceForPaths(dirs, m.Source, sources); err != nil {
				return err
			}
		}
		return nil
	})
}

func (s directorySession) localVolumeNames(volumes map[string]bool) error {
	path := s.api + "/volumes?filters=" + url.QueryEscape(`{"driver":["local"]}`)
	err := walkBoundJSON(s.ctx, s.stream, path, func(dec *json.Decoder) error {
		delim := func(want json.Delim) bool { tok, err := dec.Token(); return err == nil && tok == want }
		if !delim('{') {
			return directoryReferencesUnknown()
		}
		var haveVolumes, haveWarnings bool
		for dec.More() {
			field, err := dec.Token()
			if err != nil {
				return directoryReferencesUnknown()
			}
			switch field {
			case "Volumes":
				if haveVolumes || !delim('[') {
					return directoryReferencesUnknown()
				}
				haveVolumes = true
				seen := map[string]bool{}
				for dec.More() {
					var v struct{ Name boundString }
					if err := dec.Decode(&v); err != nil {
						return directoryReferencesUnknown()
					}
					name := string(v.Name)
					if !inventoryVolumeName.MatchString(name) || seen[name] {
						return directoryReferencesUnknown()
					}
					seen[name] = true
					volumes[name] = true
				}
				if !delim(']') {
					return directoryReferencesUnknown()
				}
			case "Warnings":
				// Only an explicit null or empty array certifies completeness.
				tok, err := dec.Token()
				if haveWarnings || err != nil || tok != nil && (tok != json.Delim('[') || dec.More() || !delim(']')) {
					return directoryReferencesUnknown()
				}
				haveWarnings = true
			default:
				return directoryReferencesUnknown()
			}
		}
		if !delim('}') || !haveVolumes || !haveWarnings {
			return directoryReferencesUnknown()
		}
		return nil
	})
	if err != nil {
		return directoryReferencesUnknown()
	}
	return nil
}

func (s directorySession) volumeSources(dirs []string, name string, required bool, sources map[string]bool) error {
	if !inventoryVolumeName.MatchString(name) {
		return directoryReferencesUnknown()
	}
	r, b, err := boundRequest(s.ctx, s.stream, http.MethodGet, s.api+"/volumes/"+name, 1<<20)
	if err != nil || r.Close {
		return directoryReferencesUnknown()
	}
	if !required && r.StatusCode == http.StatusNotFound && boundMessage(b) == "get "+name+": no such volume" {
		return nil
	}
	var v struct {
		Name, Driver, Scope, Mountpoint boundString
		Options                         json.RawMessage
	}
	if r.StatusCode != http.StatusOK || json.Unmarshal(b, &v) != nil || string(v.Name) != name || v.Driver != "local" || v.Scope != "local" {
		return directoryReferencesUnknown()
	}
	if err := noteDirectorySourceForPaths(dirs, string(v.Mountpoint), sources); err != nil {
		return err
	}
	var opts map[string]string
	if json.Unmarshal(v.Options, &opts) != nil {
		return directoryReferencesUnknown()
	}
	if len(opts) == 0 {
		return nil
	}
	for opt := range strings.SplitSeq(opts["o"], ",") {
		if opt == "bind" || opt == "rbind" {
			return noteDirectorySourceForPaths(dirs, opts["device"], sources)
		}
	}
	return directoryReferencesUnknown()
}
