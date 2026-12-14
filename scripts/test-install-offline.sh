#!/usr/bin/env bash
# Exercise the release installer's CLI and downloads with Git Bash and standard-library Python.
set -euo pipefail
installer=$(dirname "$0")/install.sh
scratch=$(mktemp -d)
trap 'rm -rf -- "$scratch"' EXIT
TEST_PYTHON=$(type -P python3 || type -P python)
export TEST_PYTHON PYTHONIOENCODING=utf-8
mkdir "$scratch/bin"
export PATH="$scratch/bin:$PATH"
printf '#!/bin/sh\necho "Linux x86_64"\n' > "$scratch/bin/uname"
cat > "$scratch/bin/python3" <<'SH'
#!/usr/bin/env bash
exec "$TEST_PYTHON" "$TEST_RUNNER" "$@"
SH
chmod +x "$scratch/bin/"*
export TEST_RUNNER="$scratch/runner.py"
cat > "$TEST_RUNNER" <<'PY'
import hashlib
import os
from pathlib import Path
import subprocess
import sys
import tempfile
from unittest.mock import MagicMock, Mock, patch

# Bash supplies the actual installer program on stdin and its chosen --version in argv.
assert sys.argv[1:3] == ['-I', '-c']
del sys.argv[1:4]
sys.stdout.reconfigure(newline='\n')
source = sys.stdin.read()
definitions, entry = source.split('\nparser = ', 1)
installer = {}
with patch.dict(sys.modules, fcntl=Mock(LOCK_EX=2, LOCK_NB=4), pwd=Mock(), grp=Mock()):
    exec(definitions, installer)

asset = 'stackpier-linux-amd64'
binary = b'offline release fixture\n'
checksum = hashlib.sha256(binary).hexdigest() + '  ' + asset + '\n'


def command(args, **kwargs):
    if list(args) == ['systemctl', '--version']:
        return subprocess.CompletedProcess(args, 0, stdout='systemd 243\n')
    if args[0] != 'curl':
        raise AssertionError(f'unexpected command {args}')
    url, = (arg for arg in args if str(arg).startswith('https://'))
    print(url, flush=True)
    output = Path(args[args.index('-o') + 1])
    assert output.parent.parent == work
    output.write_bytes({asset: binary, 'SHA256SUMS': checksum.encode()}[url.rsplit('/', 1)[1]])


def first_install(version, path):
    assert path.read_bytes() == binary
    print('verified', version)


with tempfile.TemporaryDirectory() as tmp:
    work = Path(tmp)
    root = MagicMock(spec=Path)
    root.__fspath__.return_value = tmp
    root.is_symlink.return_value = False
    root.lstat.return_value = Mock(st_uid=0, st_mode=0o755)
    # Resume a fresh installation at its marker. All files live under the temporary root.
    initial = work / '.installing'
    initial.touch()
    host_os = Mock(O_RDONLY=os.O_RDONLY, O_DIRECTORY=0, geteuid=lambda: 0)
    installer.update(ROOT=root, INITIAL=initial, VERSION=work / 'VERSION', PENDING=work / '.pending-upgrade',
                     os=host_os, install_updater=Mock(), unit_state=lambda: 'not-found', first_install=first_install, config=dict)
    with patch.object(subprocess, 'run', side_effect=command):
        exec('parser = ' + entry, installer)
PY

assert_downloads() {
    local version=$1 base=https://github.com/kongshan4219/stackpier/releases/download
    shift
    echo "Checking downloads for $version ($*)"
    bash "$@" > "$scratch/output"
    printf '%s\n' "$base/$version/stackpier-linux-amd64" "$base/$version/SHA256SUMS" "verified $version" > "$scratch/expected"
    grep -E '^(https://|verified )' "$scratch/output" | diff -u "$scratch/expected" -
}

for version in '' 1.2.3 v1.2 v1.2.3.4 v1.2.3-rc1 v1.2.3-pre1 v1.2.3-pre-pre 'v1.2.3/pre'; do
    status=0
    bash "$installer" --version "$version" > "$scratch/output" 2> "$scratch/error" || status=$?
    if [[ $status != 2 || -s $scratch/output ]] || ! grep -q 'error:' "$scratch/error"; then
        echo "expected argument rejection before downloading for '$version' (exit $status)" >&2
        exit 1
    fi
done
echo 'Invalid versions rejected before download'

for version in v1.2.30 v1.2.30-pre; do
    assert_downloads "$version" "$installer" --version "$version"
    sed "s/^release_version=''$/release_version='$version'/" "$installer" > "$scratch/install.sh"
    assert_downloads "$version" "$scratch/install.sh"
done
assert_downloads v2.0.0 "$scratch/install.sh" --version v2.0.0
echo 'Offline installer tests passed'
