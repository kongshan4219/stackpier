package driver

import (
	"context"
	"encoding/json"
	"maps"
	"path"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/kongshan4219/stackpier/internal/remote"
)

func directoryReferencesUnknown() error {
	return validationError("workload_dir", "directory_references_unconfirmed", "cannot verify paths referencing the workload directory; retaining directory")
}
func directoryReferenced() error {
	return validationError("workload_dir", "directory_referenced", "a Docker mount references the workload directory; retaining directory")
}

const directoryMountFormat = `{"ID":{{json .ID}},` + mountListStart + `,"Source":{{json $m.Source}},"Name":{{json $m.Name}}` + mountListEnd + `}`

// Project only the bind device, not arbitrary driver options (e.g. credentials).
// A local driver can also mount other filesystems; don't guess about their backing paths.
const directoryVolumeFormat = `{"Name":{{json .Name}},"Driver":{{json .Driver}},"Scope":{{json .Scope}},"Mountpoint":{{json .Mountpoint}},"Device":` +
	`{{if ne .Driver "local"}}null{{else if not .Options}}""{{else}}{{$bind := false}}{{range split (index .Options "o") ","}}{{if or (eq . "bind") (eq . "rbind")}}{{$bind = true}}{{end}}{{end}}` +
	`{{if and $bind (index .Options "device")}}{{json (index .Options "device")}}{{else}}null{{end}}{{end}}}`

func hostPathWithin(p, parent string) bool {
	return p == parent || parent == "/" || strings.HasPrefix(p, parent+"/")
}
func hostPathsOverlap(a, b string) bool { return hostPathWithin(a, b) || hostPathWithin(b, a) }
func cleanHostPath(p string) bool {
	return path.IsAbs(p) && path.Clean(p) == p && !containsControlChar(p) && utf8.ValidString(p) && !strings.ContainsRune(p, utf8.RuneError)
}

// Called after down and project absence checks: everyone still attached counts,
// including stopped containers and read-only mounts outside StackPier. This is
// a safety check for rm -rf, never an import of Engine-wide volume inventory.
func (d *DockerComposeDriver) checkRemoveDirectoryReferences(ctx context.Context, target remote.Target, priv dockerPrivilege, dir string, volumes map[string]bool) error {
	sources := map[string]bool{}
	err := d.visitMounts(ctx, target, priv, "", directoryMountFormat, directoryReferencesUnknown, func(c directMountInspect) error {
		if c.Mounts == nil {
			return directoryReferencesUnknown()
		}
		for _, m := range c.Mounts {
			switch m.Type {
			case "volume":
				if !inventoryVolumeName.MatchString(m.Name) {
					return directoryReferencesUnknown()
				}
				volumes[m.Name] = true
			case "bind", "image":
			case "tmpfs":
				if m.Source == "" || m.Source == "tmpfs" {
					continue
				}
			default:
				return directoryReferencesUnknown()
			}
			if err := noteDirectorySource(dir, m.Source, sources); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	// Container history cannot exclude a detached local bind volume (including
	// pre-inventory deployments). Its device remains data even with no users.
	// This read is only an rm -rf veto: no discovery/import or volume mutation.
	res, err := d.exec.Exec(ctx, target, cLocaleCmd(priv.dockerEnv()+"docker volume ls -q --filter driver=local"))
	if err != nil || res.ExitCode != 0 || res.Stderr != "" {
		return directoryReferencesUnknown()
	}
	if res.Stdout != "" {
		for name := range strings.SplitSeq(strings.TrimSuffix(res.Stdout, "\n"), "\n") {
			if !inventoryVolumeName.MatchString(name) {
				return directoryReferencesUnknown()
			}
			volumes[name] = true // listed now: require a successful exact-name inspect
		}
	}
	return d.checkVolumeBackingPaths(ctx, target, priv, dir, volumes, sources)
}

func noteDirectorySource(dir, source string, sources map[string]bool) error {
	if !cleanHostPath(source) {
		return directoryReferencesUnknown()
	}
	if hostPathsOverlap(source, dir) {
		return directoryReferenced()
	}
	sources[source] = true
	return nil
}

// A history-only name may be absent. Every currently listed or mounted
// volume must return verifiable backing paths on the same Engine.
func (d *DockerComposeDriver) checkVolumeBackingPaths(ctx context.Context, target remote.Target, priv dockerPrivilege, dir string, volumes map[string]bool, sources map[string]bool) error {
	if sources == nil {
		sources = map[string]bool{}
	}
	for _, n := range slices.Sorted(maps.Keys(volumes)) {
		if !inventoryVolumeName.MatchString(n) {
			return directoryReferencesUnknown()
		}
		// This is a read, not a volume deletion: negotiate the installed API
		// and validate the returned name and local scope, including on Swarm.
		r, err := d.exec.Exec(ctx, target, cLocaleCmd(priv.dockerEnv()+"docker volume inspect --format "+ShellQuote(directoryVolumeFormat)+" -- "+ShellQuote(n)))
		if err != nil {
			return directoryReferencesUnknown()
		}
		if r.ExitCode != 0 {
			if !volumes[n] && (localVolumeMissing(r, n) || volumeDiagnostic(r, "Error: No such volume: "+n)) {
				continue
			}
			return directoryReferencesUnknown()
		}
		var v struct {
			Name, Driver, Scope, Mountpoint string
			Device                          *string
		}
		if r.Stderr != "" || json.Unmarshal([]byte(r.Stdout), &v) != nil || v.Name != n || v.Scope != "local" || v.Driver != "local" || v.Device == nil {
			return directoryReferencesUnknown()
		}
		if err := noteDirectorySource(dir, v.Mountpoint, sources); err != nil {
			return err
		}
		if *v.Device != "" {
			if err := noteDirectorySource(dir, *v.Device, sources); err != nil {
				return err
			}
		}
	}
	if len(sources) == 0 {
		return nil
	}
	return d.checkPhysicalDirectoryPaths(ctx, target, priv.fileSudo, dir, slices.Sorted(maps.Keys(sources)))
}

// Keep private paths out of SSH command strings. Do not normalize a symlink
// lexically: even an intermediate link in a path can be broken by deletion.
func (d *DockerComposeDriver) checkPhysicalDirectoryPaths(ctx context.Context, target remote.Target, sudo bool, dir string, sources []string) error {
	if d.uploader == nil {
		return directoryReferencesUnknown()
	}
	stage, err := d.openComposeStage(ctx, target, "directory", nil)
	if err != nil {
		return directoryReferencesUnknown()
	}
	defer d.cleanupComposeStage(ctx, target, stage, nil)
	manifest := path.Join(stage, "paths")
	records := strings.Join(sources, "\x00") + "\x00"
	if err := d.uploadFile(ctx, target, manifest, strings.NewReader(records)); err != nil {
		return directoryReferencesUnknown()
	}
	r, err := d.exec.Exec(ctx, target, cLocaleCmd(sudoPrefix(sudo)+"xargs -0 -r realpath -e -P -z -- < "+ShellQuote(manifest)))
	if err != nil || r.ExitCode != 0 || r.Stderr != "" || r.Stdout != records {
		return directoryReferencesUnknown()
	}
	// realpath cannot distinguish bind aliases. Compare filesystem-relative
	// paths in mountinfo (major:minor, mount root, mount point). Project only
	// these fields, never mount options. checkComposePaths verified dir has no links.
	// nsfs names a pinned network namespace by inode (net:[N]), not a host
	// path. Give it a filesystem-relative coordinate so two binds of the same
	// namespace still compare equal. Never reinterpret a relative root on any
	// other filesystem, or discard unrelated records from the table.
	const table = `awk 'NF < 10 || $(NF-3) != "-" {exit 1}
		$(NF-2) == "nsfs" && $4 ~ /^net:\[[0-9]+\]$/ {print $3, "/" $4, $5; next}
		{print $3, $4, $5}' /proc/self/mountinfo`
	r, err = d.exec.Exec(ctx, target, cLocaleCmd(sudoPrefix(sudo)+table))
	if err != nil || r.ExitCode != 0 || r.Stderr != "" {
		return directoryReferencesUnknown()
	}
	return checkDirectoryMountTable(dir, sources, r.Stdout)
}

var (
	mountDeviceNumber = regexp.MustCompile(`^[0-9]+:[0-9]+$`)
	mountPathUnescape = strings.NewReplacer(`\040`, " ", `\134`, `\`)
	knownMountEscapes = strings.NewReplacer(`\040`, "", `\134`, "")
)

func checkDirectoryMountTable(dir string, sources []string, table string) error {
	type mount struct{ device, root, point string }
	var mounts []mount
	rootSeen := false
	for _, line := range strings.Split(strings.TrimSuffix(table, "\n"), "\n") {
		f := strings.Split(line, " ")
		if len(f) != 3 || !mountDeviceNumber.MatchString(f[0]) {
			return directoryReferencesUnknown()
		}
		// Mountinfo escapes space, tab, newline and backslash. Unrecognized or
		// control-containing paths are not suitable for a directory clearance.
		for _, p := range f[1:] {
			if strings.Contains(p, `\`) && strings.Contains(knownMountEscapes.Replace(p), `\`) {
				return directoryReferencesUnknown()
			}
		}
		m := mount{f[0], mountPathUnescape.Replace(f[1]), mountPathUnescape.Replace(f[2])}
		if !cleanHostPath(m.root) || !cleanHostPath(m.point) {
			return directoryReferencesUnknown()
		}
		rootSeen = rootSeen || m.point == "/"
		mounts = append(mounts, m)
	}
	if !rootSeen {
		return directoryReferencesUnknown()
	}
	// Include all covering records rather than guessing which stacked mount is
	// visible. Also check any nested mount of a source (recursive binds).
	relative := func(p string, m mount) string { return path.Join(m.root, strings.TrimPrefix(p, m.point)) }
	for _, dm := range mounts {
		if !hostPathWithin(dir, dm.point) {
			continue
		}
		inside := relative(dir, dm)
		for _, source := range sources {
			for _, sm := range mounts {
				if dm.device != sm.device {
					continue
				}
				if hostPathWithin(source, sm.point) && hostPathsOverlap(inside, relative(source, sm)) || hostPathWithin(sm.point, source) && hostPathsOverlap(inside, sm.root) {
					return directoryReferenced()
				}
			}
		}
	}
	return nil
}
