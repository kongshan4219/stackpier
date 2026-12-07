package driver

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"path"
	"strings"

	"github.com/kongshan4219/stackpier/internal/remote"
	"go.yaml.in/yaml/v3"
)

// The only pre-view Compose invocation is a generated, file-free interpolation
// service in staging. In particular config --no-interpolate is NOT an input
// enumerator: it processes include/extends and can open the published .env.
type candidateView struct {
	d         *DockerComposeDriver
	ctx       context.Context
	target    remote.Target
	priv      dockerPrivilege
	ns        ComposeNamespace
	stage     string
	sources   map[[2]string]string
	documents int
	imports   map[[2]string]string
}

// raw is the exact content uploaded to ns.ComposePath, never the published file.
func (d *DockerComposeDriver) prepareCandidate(ctx context.Context, target remote.Target, priv dockerPrivilege, ns ComposeNamespace, raw string) (candidateView, error) {
	v := candidateView{d: d, ctx: ctx, target: target, priv: priv, ns: ns, stage: path.Dir(ns.ComposePath), sources: map[[2]string]string{}, imports: map[[2]string]string{}}
	file, err := v.document(raw, "root", ns.WorkloadDir, ns.ComposePath)
	if err != nil {
		return v, err
	}
	v.ns.ComposePath = file
	return v, nil
}

func (v *candidateView) checkedResourceFile(file string) bool {
	_, ok := v.sources[[2]string{file, "live"}]
	return ok
}

func (v *candidateView) put(file string, data []byte) error {
	if err := v.d.requireExecAndUploader(); err != nil {
		return err
	}
	if err := v.d.uploader.Upload(v.ctx, v.target, file, bytes.NewReader(data)); err != nil {
		return mapRemoteError(safeComposeExecError(err))
	}
	return nil
}
func (v *candidateView) exec(cmd string) (string, error) {
	r, err := v.d.exec.Exec(v.ctx, v.target, cmd)
	if err != nil {
		return "", mapRemoteError(safeComposeExecError(err))
	}
	if r.ExitCode != 0 {
		return "", composeResolverError(r)
	}
	return r.Stdout, nil
}

func (v *candidateView) document(raw, kind, dir, original string) (string, error) {
	doc, err := parseCandidate(raw, kind)
	if err != nil {
		return "", err
	}
	if kind == "root" && !doc.rewritten && len(doc.refs) == 0 {
		return original, nil
	}
	v.documents++
	if v.documents > 32 {
		return "", unsupportedCandidate("too many documents in candidate view")
	}
	file := path.Join(v.stage, fmt.Sprintf("candidate-%d.yaml", v.documents))
	expr := map[string]string{}
	for _, ref := range doc.refs {
		if strings.Contains(ref.node.Value, "$") {
			expr[ref.node.Value] = ""
		}
	}
	if len(expr) > 0 {
		if err := v.interpolate(expr); err != nil {
			return "", err
		}
	}
	for _, r := range doc.refs {
		p := r.node.Value
		if s, ok := expr[p]; ok {
			p = s
		}
		relative := !path.IsAbs(p) && !strings.HasPrefix(p, v.ns.WorkloadDir+"/")
		live := r.kind == "resource"
		p, err = v.localPath(dir, p, live)
		if err != nil {
			return "", err
		}
		isDoc := r.kind == "extends" || r.kind == "include"
		var staged string
		switch p {
		case path.Join(v.ns.WorkloadDir, "compose.yaml"), path.Join(v.ns.WorkloadDir, ".env"):
			if isDoc || live {
				return "", unsupportedCandidate("candidate imports and file-backed resources cannot reference managed control files")
			}
			staged = v.ns.EnvPath
			if path.Base(p) == "compose.yaml" {
				staged = v.ns.ComposePath
			}
		default:
			mode := "copy"
			if live {
				mode = "live"
			}
			staged, err = v.sourceFile(p, mode)
			if err != nil {
				return "", err
			}
		}
		if isDoc {
			base := path.Dir(p)
			staged, err = v.importFile(p, staged, r.kind)
			if err != nil {
				return "", err
			}
			if r.kind == "include" {
				// Pin BOTH directories: the imported resources keep their original path
				// base, but even discovery must not fall back to project_directory/.env.
				val := map[string]string{"path": staged, "project_directory": base, "env_file": v.ns.EnvPath}
				for k, s := range val {
					val[k] = strings.ReplaceAll(s, "$", "$$")
				}
				if err := r.node.Encode(val); err != nil {
					return "", invalidComposeConfig()
				}
				continue
			}
		}
		// Keep native project-relative path resolution for durable resources,
		// but never re-evaluate the expression we just checked.
		if live && relative {
			if rel, ok := strings.CutPrefix(p, dir+"/"); ok {
				staged = rel
			}
		}
		candidateLiteral(r.node, staged)
	}
	body, err := yaml.Marshal(doc.root)
	if err != nil {
		return "", invalidComposeConfig()
	}
	if len(body) > candidateMaxBytes {
		return "", unsupportedCandidate("prepared candidate YAML exceeds 4 MiB")
	}
	return file, v.put(file, body)
}

func (v *candidateView) importFile(p, staged, kind string) (string, error) {
	key := [2]string{p, kind}
	if file, ok := v.imports[key]; ok {
		return file, nil
	}
	base := path.Dir(p)
	if kind == "include" && base != v.ns.WorkloadDir {
		// A separate implicit dotenv changes interpolation scope. Reject without reading it.
		if _, err := v.sourceFile(path.Join(base, ".env"), "absent"); err != nil {
			return "", err
		}
	}
	body, err := v.exec("cat -- " + ShellQuote(staged))
	if err != nil {
		return "", err
	}
	file, err := v.document(body, kind, base, staged)
	if err == nil {
		v.imports[key] = file
	}
	return file, err
}

func (v *candidateView) interpolate(expr map[string]string) error {
	paths := make([]string, 0, len(expr))
	for p := range expr {
		paths = append(paths, p)
	}
	body, err := json.Marshal(map[string]any{"services": map[string]any{"paths": map[string]any{"image": "scratch", "command": paths}}})
	if err != nil {
		return invalidComposeConfig()
	}
	ns := v.ns
	ns.WorkloadDir = v.stage
	ns.ComposePath = path.Join(v.stage, "candidate-expressions.json")
	if err := v.put(ns.ComposePath, body); err != nil {
		return err
	}
	out, err := v.exec(composeConfigCmd(v.priv, ns, ""))
	if err != nil {
		return err
	}
	var model struct {
		Services struct{ Paths struct{ Command []string } }
	}
	if json.Unmarshal([]byte(out), &model) != nil || len(model.Services.Paths.Command) != len(paths) {
		return invalidComposeConfig()
	}
	for i, p := range paths {
		expr[p] = strings.ReplaceAll(model.Services.Paths.Command[i], "$$", "$")
	}
	return nil
}

func (v *candidateView) localPath(dir, p string, live bool) (string, error) {
	bad := func() (string, error) {
		return "", unsupportedCandidate("candidate file references must resolve to files inside the managed workload directory (no home, remote or platform-specific paths)")
	}
	if p == "" || containsControlChar(p) || strings.HasPrefix(p, "~") || strings.Contains(p, `\`) || strings.Contains(p, "://") || strings.HasPrefix(p, "//") || strings.HasSuffix(p, "/") {
		return bad()
	}
	root := v.ns.WorkloadDir
	// A path already prefixed with the managed root is fully qualified.
	if path.IsAbs(p) || strings.HasPrefix(p, root+"/") {
		// Compose can pass absolute paths straight to open(2); normalizing
		// a symlink/.. pair here could select a different input.
		if p != path.Clean(p) {
			return "", unsupportedCandidate("absolute candidate file paths must be canonical")
		}
	} else {
		if strings.Contains(p, ":") {
			return bad()
		}
		p = path.Join(dir, p)
	}
	if live && (p == v.stage || strings.HasPrefix(p, v.stage+"/")) {
		return "", unsupportedCandidate("candidate file-backed resource must outlive staging")
	}
	if !strings.HasPrefix(p, root+"/") && !(live && path.IsAbs(p) && p != "/") {
		return bad()
	}
	return p, nil
}

// Read only individually declared regular files, as the SSH identity, into
// the private stage. Unselected/missing optional files remain absent. File
// names may be interpolated secrets: transfer them as data and use shell
// builtins/redirection, never pass them to an external process as arguments.
// Deploy has already checked the workload directory and its ancestor chain.
func (v *candidateView) sourceFile(p, mode string) (string, error) {
	key := [2]string{p, mode}
	if f, ok := v.sources[key]; ok {
		return f, nil
	}
	if len(v.sources) >= 32 {
		return "", unsupportedCandidate("candidate exceeds the 32 referenced file limit")
	}
	file := path.Join(v.stage, fmt.Sprintf("input-%d", len(v.sources)))
	manifest := path.Join(v.stage, "candidate-path")
	if err := v.put(manifest, []byte(p+"\n")); err != nil {
		return "", err
	}
	// Inspect subdirectories from the prechecked root down. stat only sees '.'
	// or a generated stage filename. No traversal through a link or writable
	// subdirectory; -ef also catches hardlink/bind aliases of control files.
	script := `set -eu
umask 077
root=$1; dest=$2; mode=$3; manifest=$4
# mountinfo field 5 includes same-device binds. Read the possibly secret
# path from the manifest, not -v/argv. Decode mountinfo octal escapes
# character-by-character so mawk/gawk/busybox awk all match identically.
LC_ALL=C awk -v root="$root" '
function unesc(s,    out, i, c, oct) {
  out = ""
  for (i = 1; i <= length(s); i++) {
    c = substr(s, i, 1)
    if (c == "\\" && i + 3 <= length(s)) {
      oct = substr(s, i + 1, 3)
      if (oct == "040") { out = out " "; i += 3; continue }
      if (oct == "011") { out = out "\t"; i += 3; continue }
      if (oct == "012") { out = out "\n"; i += 3; continue }
      if (oct == "134") { out = out "\\"; i += 3; continue }
    }
    out = out c
  }
  return out
}
FILENAME==ARGV[1] {p=$0; next}
NF<10 || $5!~ /^\// || $0!~ / - / {exit 1}
{n++; mp=unesc($5); if ((mp==root || index(mp,root "/")==1) && (mp==p || index(p,mp "/")==1)) exit 1}
END {if(!n || !length(p)) exit 1}' "$manifest" /proc/self/mountinfo || exit 91
# Distinguish a genuinely absent managed root from one hidden by EACCES.
# Otherwise -ef against its control files could report false for a live alias.
d=$root
while [ ! -e "$d" ]; do parent=${d%/*}; [ "$parent" != "$d" ] || exit 1; d=${parent:-/}; done
[ -d "$d" ] && [ -x "$d" ] || exit 1
IFS= read -r p < "$manifest"
case "$p" in "$root"/*) base=$root;rel=${p#"$root"/};; /*) [ "$mode" = live ] || exit 1; base=/;rel=${p#/};; *) exit 1;; esac
missing() { [ "$mode" != live ] || exit 1; printf 'MISSING\n'; exit 0; }
[ -e "$base" ] || missing
cd -- "$base"
while [ "${rel#*/}" != "$rel" ]; do
 part=./${rel%%/*}; rel=${rel#*/}
 [ ! -L "$part" ] || exit 1
 [ -e "$part" ] || missing
 cd -- "$part"
 meta=$(stat -c '%u:%a' .)
 { [ "${meta%%:*}" = 0 ] || [ "${meta%%:*}" = "$(id -u)" ]; } && [ $((0${meta#*:} & 022)) -eq 0 ] || exit 1
done
p=./$rel
[ ! -L "$p" ] || exit 1
[ -e "$p" ] || missing
[ "$mode" != absent ] && [ -f "$p" ] && [ ! "$p" -ef "$root/.env" ] && [ ! "$p" -ef "$root/compose.yaml" ] || exit 1
# Docker must use the persistent file, not an ephemeral copy. No open/read.
if [ "$mode" = live ]; then printf 'LIVE\n'; exit 0; fi
exec 3< "$p"
[ -f /dev/fd/3 ] && [ ! /dev/fd/3 -ef "$root/.env" ] && [ ! /dev/fd/3 -ef "$root/compose.yaml" ] || exit 1
meta=$(stat -L -c '%u:%a:%h:%s' /dev/fd/3)
owner=${meta%%:*}; rest=${meta#*:}; perms=${rest%%:*}; rest=${rest#*:}
{ [ "$owner" = 0 ] || [ "$owner" = "$(id -u)" ]; } && [ $((0$perms & 022)) -eq 0 ] && [ "${rest%%:*}" = 1 ] && [ "${rest#*:}" -le 4194304 ] || exit 1
head -c 4194305 <&3 > "$dest"
[ "$(stat -c %s "$dest")" -le 4194304 ] || exit 1
printf 'COPIED\n'`
	res, err := v.d.exec.Exec(v.ctx, v.target, "sh -c "+ShellQuote(script)+" sh "+ShellQuote(v.ns.WorkloadDir)+" "+ShellQuote(file)+" "+mode+" "+ShellQuote(manifest))
	if err != nil {
		return "", mapRemoteError(safeComposeExecError(err))
	}
	if res.ExitCode == 91 {
		return "", unsupportedCandidate("cannot confirm candidate input path is free of workload mounts")
	}
	status := strings.TrimSpace(res.Stdout)
	if res.ExitCode != 0 || !(mode == "copy" && (status == "COPIED" || status == "MISSING") || mode == "absent" && status == "MISSING" || mode == "live" && status == "LIVE") {
		if mode == "live" {
			return "", unsupportedCandidate("candidate file-backed resource must be a persistent regular file in a trusted directory, not a link or alias of a managed file")
		}
		if mode == "absent" {
			return "", unsupportedCandidate("candidate include subdirectory must not have its own .env")
		}
		return "", unsupportedCandidate("candidate reference must be an SSH-readable regular file of at most 4 MiB in a trusted directory, not a link or alias of a managed file")
	}
	if mode == "live" {
		file = p
	}
	v.sources[key] = file
	return file, nil
}
