package driver

import (
	"context"
	"encoding/json"
	"errors"
	"path"
	"regexp"
	"sort"
	"strings"

	"github.com/kongshan4219/stackpier/internal/apperr"
)

// Removal checks deliberately read the live Engine, not the retired volume
// inventory/database. Only path/identity facts leave the target, and no
// unrelated container, network or volume is changed by these checks.
const removalContainers = "docker container ls --all --quiet --no-trunc"
const removalVolumes = "docker volume ls --quiet --filter driver=local"

var removalContainerID = regexp.MustCompile(`^[a-f0-9]{64}$`)

func removalUnknown() error    { return &projectRefused{reason: "directory_references_unconfirmed"} }
func removalReferenced() error { return &projectRefused{reason: "directory_referenced"} }

func (r *systemdProjectRunner) removalRead(ctx context.Context, command string) (string, error) {
	result, err := r.execPrivSh(ctx, command)
	// A successful command with warnings is not a complete inventory. Never
	// attach remote stderr or the inspect payload to the user's task log.
	if err != nil || result.ExitCode != 0 || result.Stderr != "" || len(result.Stdout) > 4<<20 {
		return "", removalUnknown()
	}
	return result.Stdout, nil
}

func removalNames(raw string, valid *regexp.Regexp) ([]string, error) {
	if raw == "" {
		return nil, nil
	}
	lines := strings.Split(strings.TrimSuffix(raw, "\n"), "\n")
	if len(lines) > 4096 {
		return nil, removalUnknown()
	}
	seen := map[string]bool{}
	for _, v := range lines {
		if !valid.MatchString(v) || seen[v] {
			return nil, removalUnknown()
		}
		seen[v] = true
	}
	return lines, nil
}

// Resolve the same host-local daemon used by Compose and reject a changed
// identity across the inspection and down commands. A remote Docker context
// cannot authorize recursive deletion on the SSH host.
const removalLocalContext = `docker context inspect --format '{{(index .Endpoints "docker").Host}}'`
const removalEngineID = `docker info --format '{{json .ID}}'`

func (r *systemdProjectRunner) removalEngine(ctx context.Context) (string, error) {
	raw, err := r.removalRead(ctx, removalLocalContext)
	if err != nil {
		return "", err
	}
	if strings.TrimSuffix(raw, "\n") != "unix:///var/run/docker.sock" && strings.TrimSuffix(raw, "\n") != "unix:///run/docker.sock" {
		return "", removalUnknown()
	}
	raw, err = r.removalRead(ctx, removalEngineID)
	if err != nil {
		return "", err
	}
	var id string
	if json.Unmarshal([]byte(raw), &id) != nil || id == "" || len(id) > 256 || containsControlChar(id) {
		return "", removalUnknown()
	}
	return id, nil
}

func (r *systemdProjectRunner) removalSameEngine(ctx context.Context, id string) error {
	current, err := r.removalEngine(ctx)
	if err != nil {
		return err
	}
	if current != id {
		return removalUnknown()
	}
	return nil
}

func (r *systemdProjectRunner) removalProjectContainers(ctx context.Context, slug string) ([]string, error) {
	raw, err := r.removalRead(ctx, removalContainers+" --filter "+ShellQuote("label=com.docker.compose.project="+ManagedComposeProjectName(slug)))
	if err != nil {
		return nil, err
	}
	return removalNames(raw, removalContainerID)
}

func (r *systemdProjectRunner) removalAutoRemove(ctx context.Context, slug string) error {
	ids, err := r.removalProjectContainers(ctx, slug)
	if err != nil {
		return err
	}
	for _, id := range ids {
		raw, err := r.removalRead(ctx, "docker container inspect --format "+ShellQuote("{{json .HostConfig.AutoRemove}}")+" "+ShellQuote(id))
		if err != nil {
			return err
		}
		switch strings.TrimSuffix(raw, "\n") {
		case "false":
		case "true":
			return &projectRefused{reason: "auto_remove_volume_risk"}
		default:
			return removalUnknown()
		}
	}
	return nil
}

func (r *systemdProjectRunner) removalProjectAbsent(ctx context.Context, slug string) error {
	ids, err := r.removalProjectContainers(ctx, slug)
	if err != nil {
		return err
	}
	if len(ids) > 0 {
		return &projectRefused{reason: "remove_unverified"}
	}
	raw, err := r.removalRead(ctx, "docker network ls --quiet --filter "+ShellQuote("label=com.docker.compose.project="+ManagedComposeProjectName(slug)))
	if err != nil {
		return err
	}
	if raw != "" {
		return &projectRefused{reason: "remove_unverified"}
	}
	return nil
}

// Project the mount table to the shared filesystem-relative alias checker.
// Reject partial, malformed or missing root records instead of assuming the
// host is unmounted. Same-device bind mounts are not caught by rm -x alone.
func (r *systemdProjectRunner) removalMountTable(ctx context.Context, root string) (string, error) {
	result, err := r.execPrivSh(ctx, "cat /proc/self/mountinfo")
	if err != nil || result.ExitCode != 0 || result.Stderr != "" || len(result.Stdout) > 8<<20 {
		return "", &projectRefused{reason: "mount_check_failed"}
	}
	var table strings.Builder
	rootSeen := false
	for _, line := range strings.Split(strings.TrimSuffix(result.Stdout, "\n"), "\n") {
		f := strings.Fields(line)
		sep := -1
		for i, v := range f {
			if v == "-" {
				sep = i
				break
			}
		}
		if len(f) < 10 || sep < 6 || sep+4 != len(f) || !mountDeviceNumber.MatchString(f[2]) {
			return "", &projectRefused{reason: "mount_check_failed"}
		}
		base, point := f[3], f[4]
		if f[sep+1] == "nsfs" && strings.HasPrefix(base, "net:[") && strings.HasSuffix(base, "]") {
			base = "/" + base
		}
		for _, p := range []string{base, point} {
			if strings.Contains(knownMountEscapes.Replace(p), `\`) || !cleanHostPath(mountPathUnescape.Replace(p)) {
				return "", &projectRefused{reason: "mount_check_failed"}
			}
		}
		mp := mountPathUnescape.Replace(point)
		rootSeen = rootSeen || mp == "/"
		if hostPathWithin(mp, root) {
			return "", &projectRefused{reason: "mount_boundary", path: path.Base(mp)}
		}
		table.WriteString(f[2] + " " + base + " " + point + "\n")
	}
	if !rootSeen {
		return "", &projectRefused{reason: "mount_check_failed"}
	}
	return table.String(), nil
}

func (r *systemdProjectRunner) removalReferences(ctx context.Context, root string) error {
	sources := map[string]bool{}
	add := func(source string) error {
		if !cleanHostPath(source) {
			return removalUnknown()
		}
		if hostPathsOverlap(source, root) {
			return removalReferenced()
		}
		sources[source] = true
		return nil
	}
	raw, err := r.removalRead(ctx, removalContainers)
	if err != nil {
		return err
	}
	ids, err := removalNames(raw, removalContainerID)
	if err != nil {
		return err
	}
	for _, id := range ids {
		raw, err = r.removalRead(ctx, "docker container inspect --format "+ShellQuote("{{json .Mounts}}")+" "+ShellQuote(id))
		if err != nil {
			return err
		}
		var mounts []struct{ Type, Source string }
		if json.Unmarshal([]byte(raw), &mounts) != nil || mounts == nil {
			return removalUnknown()
		}
		for _, m := range mounts {
			switch m.Type {
			case "tmpfs":
				if m.Source == "" || m.Source == "tmpfs" {
					continue
				}
			case "bind", "volume", "image":
			default:
				return removalUnknown()
			}
			if err := add(m.Source); err != nil {
				return err
			}
		}
	}
	raw, err = r.removalRead(ctx, removalVolumes)
	if err != nil {
		return err
	}
	volumes, err := removalNames(raw, inventoryVolumeName)
	if err != nil {
		return err
	}
	for _, name := range volumes {
		raw, err = r.removalRead(ctx, "docker volume inspect --format "+ShellQuote("{{json .}}")+" "+ShellQuote(name))
		if err != nil {
			return err
		}
		var v struct {
			Name, Driver, Mountpoint string
			Options                  map[string]string
		}
		if json.Unmarshal([]byte(raw), &v) != nil || v.Name != name || v.Driver != "local" {
			return removalUnknown()
		}
		if err := add(v.Mountpoint); err != nil {
			return err
		}
		if len(v.Options) > 0 {
			bind := false
			for _, opt := range strings.Split(v.Options["o"], ",") {
				bind = bind || opt == "bind" || opt == "rbind"
			}
			if bind || path.IsAbs(v.Options["device"]) {
				if err := add(v.Options["device"]); err != nil {
					return err
				}
			} else {
				switch v.Options["type"] {
				case "nfs", "nfs4", "cifs", "tmpfs":
				default:
					return removalUnknown()
				}
			}
		}
	}
	var resolved []string
	ordered := make([]string, 0, len(sources))
	for source := range sources {
		ordered = append(ordered, source)
	}
	sort.Strings(ordered)
	for _, source := range ordered {
		// Check lexical and physical paths. Do not accept a missing/ambiguous alias.
		raw, err := r.removalRead(ctx, "realpath -e -- "+ShellQuote(source))
		if err != nil {
			return err
		}
		canonical := strings.TrimSuffix(raw, "\n")
		if !cleanHostPath(canonical) {
			return removalUnknown()
		}
		if hostPathsOverlap(canonical, root) {
			return removalReferenced()
		}
		resolved = append(resolved, canonical, source)
	}
	table, err := r.removalMountTable(ctx, root)
	if err != nil {
		return err
	}
	if err = checkDirectoryMountTableForPaths([]string{root}, resolved, table); err != nil {
		var app *apperr.AppError
		if errors.As(err, &app) {
			if details, ok := app.Details.(map[string]any); ok && details["reason"] == "directory_referenced" {
				return removalReferenced()
			}
		}
		return removalUnknown()
	}
	return nil
}
