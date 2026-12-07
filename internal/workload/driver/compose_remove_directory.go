package driver

import (
	"context"
	"path"
	"regexp"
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

func hostPathWithin(p, parent string) bool {
	return p == parent || parent == "/" || strings.HasPrefix(p, parent+"/")
}
func hostPathsOverlap(a, b string) bool { return hostPathWithin(a, b) || hostPathWithin(b, a) }
func cleanHostPath(p string) bool {
	return path.IsAbs(p) && path.Clean(p) == p && !containsControlChar(p) && utf8.ValidString(p) && !strings.ContainsRune(p, utf8.RuneError)
}

func noteDirectorySource(dir, source string, sources map[string]bool) error {
	return noteDirectorySourceForPaths([]string{dir}, source, sources)
}

func noteDirectorySourceForPaths(dirs []string, source string, sources map[string]bool) error {
	if !cleanHostPath(source) {
		return directoryReferencesUnknown()
	}
	for _, dir := range dirs {
		if hostPathsOverlap(source, dir) {
			return directoryReferenced()
		}
	}
	sources[source] = true
	return nil
}

// Keep private paths out of SSH command strings. Do not normalize a symlink
// lexically: even an intermediate link in a path can be broken by deletion.
func (d *DockerComposeDriver) checkPhysicalDirectoryPaths(ctx context.Context, target remote.Target, priv dockerPrivilege, dir string, sources []string) error {
	return d.checkPhysicalDirectoryPathsForPaths(ctx, target, priv, []string{dir}, sources)
}

func (d *DockerComposeDriver) checkPhysicalDirectoryPathsForPaths(ctx context.Context, target remote.Target, priv dockerPrivilege, dirs []string, sources []string) error {
	if len(dirs) == 0 || len(sources) == 0 {
		return nil
	}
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
	resolve := "realpath -e -P -z -- < " + ShellQuote(manifest)
	r, err := d.exec.Exec(ctx, target, cLocaleCmd(sudoPrefix(priv.fileSudo)+"xargs -0 -r "+resolve))
	// Docker backing directories may require traversal privileges even when
	// the managed tree does not. Only retry a failed direct command; a
	// successful but inconclusive read is a veto, not an escalation trigger.
	if err == nil && r.ExitCode != 0 && !priv.fileSudo && target.UseSudo && priv.hasSudo && priv.uid > 0 {
		r, err = d.exec.Exec(ctx, target, cLocaleCmd("xargs -0 -r sudo -n "+resolve))
	}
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
	r, err = d.exec.Exec(ctx, target, cLocaleCmd(sudoPrefix(priv.fileSudo)+table))
	if err != nil || r.ExitCode != 0 || r.Stderr != "" {
		return directoryReferencesUnknown()
	}
	return checkDirectoryMountTableForPaths(dirs, sources, r.Stdout)
}

var (
	mountDeviceNumber = regexp.MustCompile(`^[0-9]+:[0-9]+$`)
	mountPathUnescape = strings.NewReplacer(`\040`, " ", `\134`, `\`)
	knownMountEscapes = strings.NewReplacer(`\040`, "", `\134`, "")
)

func checkDirectoryMountTable(dir string, sources []string, table string) error {
	return checkDirectoryMountTableForPaths([]string{dir}, sources, table)
}

func checkDirectoryMountTableForPaths(dirs []string, sources []string, table string) error {
	if len(dirs) == 0 || len(sources) == 0 {
		return nil
	}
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
	for _, dir := range dirs {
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
	}
	return nil
}
