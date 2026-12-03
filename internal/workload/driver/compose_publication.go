package driver

import (
	"context"
	"fmt"
	"path"
	"strconv"

	"github.com/kongshan4219/stackpier/internal/remote"
)

// UnconfirmedPublicationError means the published pair might be the candidate
// even though Deploy failed. A status probe cannot attest the prior revision.
// Unwrap retains the underlying task error code and diagnostic.
type UnconfirmedPublicationError struct{ error }

func (e *UnconfirmedPublicationError) Unwrap() error { return e.error }

// The task claim spans publication through the completion decision. Keep the
// old pair ONLY on the target, with its original mode and ownership, in an
// exclusive directory on the destination filesystem. Stage cleanup in Deploy
// remains unconditional. No Docker command is part of this protocol.
type publication struct {
	d          *DockerComposeDriver
	target     remote.Target
	priv       dockerPrivilege
	dir, token string
}

func (p publication) command(script string, args ...string) string {
	checks := composeUserPathChecks
	if p.priv.fileSudo || p.priv.isRoot || p.priv.dockerSudo {
		checks = pathChecks
	}
	// check_dir can report that it needs sudo and exit 0: require a positive
	// acknowledgement. Never escalate privileges in response to a changed path.
	body := `set -eu
umask 077
[ "$( ` + checks + `
check_dir "$1"
printf trusted )" = trusted ] || exit 1
cd -P -- "$1"
b=$2; login_uid=$3; shift 3
exec 9< .
flock -x -w 10 9 || exit 1
` + publicationHelpers + script
	cmd := sudoPrefix(p.priv.fileSudo) + "sh -c " + ShellQuote(body) + " sh " + ShellQuote(p.dir) + " " + ShellQuote(p.token) + " " + ShellQuote(strconv.Itoa(p.priv.uid))
	for _, arg := range args {
		cmd += " " + ShellQuote(arg)
	}
	return cLocaleCompoundCmd(cmd)
}

const publicationHelpers = `
regular() {
 [ ! -L "$1" ] && [ -f "$1" ] || return 1
 meta=$(stat -c '%u:%a' -- "$1") || return 1
 { [ "${meta%%:*}" = 0 ] || [ "${meta%%:*}" = "$login_uid" ]; } && [ $((0${meta#*:} & 022)) -eq 0 ]
}
private_backup() {
 [ ! -L "$b" ] && [ -d "$b" ] && [ "$(stat -c '%u:%a' -- "$b")" = "$(id -u):700" ]
}
cleanup() {
 private_backup || return 1
 for f in compose.yaml .env; do
  rm -f -- "$b/old-$f" "$b/absent-$f" "$b/new-$f" "$b/next-$f" || return 1
 done
 rm -f -- "$b/digests" && rmdir -- "$b"
}
restore() {
 if [ -f "$b/old-$1" ]; then
  ln -T -- "$b/old-$1" "$b/next-$1" && mv -Tf -- "$b/next-$1" "$1"
 else
  regular "$b/absent-$1" && rm -f -- "$1"
 fi
}
`

const publishUpdate = `
mkdir -m 0700 -- "$b" || exit 1
private_backup || { rmdir -- "$b"; exit 1; }
trap 'cleanup' EXIT
for f in compose.yaml .env; do
 if [ -e "$f" ] || [ -L "$f" ]; then
  regular "$f" && ln -T -- "$f" "$b/old-$f" || exit 1
 else
  : > "$b/absent-$f"
 fi
done
install -m 0644 -T -- "$1" "$b/new-compose.yaml"
env_source=$2
if [ -n "$3" ]; then set -- -o "$3"; else set --; fi
install "$@" -m 0600 -T -- "$env_source" "$b/new-.env"
for f in compose.yaml .env; do ln -T -- "$b/new-$f" "$b/next-$f"; done
(cd "$b"; set -- new-compose.yaml new-.env
 for f in old-compose.yaml old-.env; do if [ -f "$f" ]; then set -- "$@" "$f"; fi; done
 sha256sum -- "$@" > digests)
# From the first rename onward, never discard backups on an ambiguous exit.
trap - EXIT
mv -Tf -- "$b/next-.env" .env
if ! mv -Tf -- "$b/next-compose.yaml" compose.yaml; then
 if restore .env; then cleanup; fi
 exit 1
fi
`

const finishUpdate = `
# finish compose publication
private_backup || exit 1
`

const rollbackUpdate = `
# restore previous controls
# Fence both files before touching either: a replacement is another
# publication, even if it has identical bytes. Also reject in-place edits.
for f in compose.yaml .env; do
 regular "$f" && regular "$b/new-$f" && [ "$f" -ef "$b/new-$f" ] || exit 1
 if [ -e "$b/old-$f" ] || [ -L "$b/old-$f" ]; then regular "$b/old-$f"; else regular "$b/absent-$f"; fi
done
regular "$b/digests" && (cd "$b" && sha256sum --status -c digests) || exit 1
restore .env
restore compose.yaml
`

func (p publication) finish(ctx context.Context, committed bool) error {
	script, step := finishUpdate, "discard compose publication backup"
	if !committed {
		script += rollbackUpdate
		step = "restore previous compose control files"
	}
	if err := p.d.runAction(ctx, p.target, p.command(script+"cleanup\n"), step, nil); err != nil {
		return fmt.Errorf("could not confirm %s; inspect %s: %w", step, path.Join(p.dir, p.token), err)
	}
	return nil
}
