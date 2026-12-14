#!/usr/bin/env bash
# Run on a disposable local Linux VM. The installation remains available for inspection.
set -euo pipefail

die() { echo "FAIL: $*" >&2; exit 1; }

[[ $# == 3 && $1 == --disposable-vm ]] ||
    die 'usage on an empty test VM: test-install.sh --disposable-vm <binary> <release-installer>'
shift
[[ -f $1 && -f $2 ]] || die 'expected a compiled binary and a release installer'
[[ $(uname -sm) == 'Linux x86_64' && $(< /proc/1/comm) == systemd ]] || die 'requires Linux amd64 with systemd as PID 1'
binary=$(realpath "$1")
installer=$(realpath "$2")
[[ -f $installer ]] || die "missing installer: $installer"

root=/opt/stackpier-server
unit=stackpier.service
asset=stackpier-linux-amd64
sudo -n true
[[ ! -e $root && ! -L $root ]] || die "$root already exists"
for database in passwd group; do
    if getent "$database" stackpier >/dev/null; then die "stackpier already exists in $database"; fi
done
# Also catch masked units, dangling links and on-disk overrides before daemon-reload.
unit_paths=$(systemd-analyze unit-paths)
while IFS= read -r dir; do
    for entry in "$dir/$unit" "$dir/$unit.d"; do
        [[ ! -e $entry && ! -L $entry ]] || die "$entry already exists"
    done
done <<< "$unit_paths"
load_state=$(systemctl show --property=LoadState --value "$unit") || [[ $load_state == not-found ]]
[[ $load_state == not-found ]] || die "$unit has load state $load_state"

scratch=$(mktemp -d)
listener_pid=
cleanup() {
    if [[ -n $listener_pid ]]; then
        kill "$listener_pid" 2>/dev/null || true
        wait "$listener_pid" 2>/dev/null || true
    fi
    rm -rf -- "$scratch"
}
# Leave the test service on the disposable VM and clean up the temporary fixtures.
trap cleanup EXIT
mkdir "$scratch/bin" "$scratch/releases"

# Occupy 8080 if the runner hasn't already done so, then find the expected successor.
python3 - "$scratch/port-ready" <<'PY' &
import errno
import pathlib
import signal
import socket
import sys

with socket.socket() as listener:
    try:
        listener.bind(('127.0.0.1', 8080))
        listener.listen()
    except OSError as err:
        if err.errno != errno.EADDRINUSE:
            raise
    for port in range(8081, 65536):
        with socket.socket() as probe:
            try:
                probe.bind(('127.0.0.1', port))
            except OSError as err:
                if err.errno == errno.EADDRINUSE:
                    continue
                raise
            pathlib.Path(sys.argv[1]).write_text(str(port))
            break
    signal.pause()
PY
listener_pid=$!
for ((i=0; i<100; i++)); do
    [[ -s $scratch/port-ready ]] && break
    kill -0 "$listener_pid" 2>/dev/null || die 'port fixture failed'
    sleep 0.1
done
[[ -s $scratch/port-ready ]] || die 'port fixture did not become ready'
expected_port=$(< "$scratch/port-ready")
expected_host=127.0.0.1

cat > "$scratch/bin/curl" <<'SH'
#!/usr/bin/env bash
set -eu
prefix=https://github.com/kongshan4219/stackpier/releases/download/
for arg in "$@"; do
    [[ $arg == "$prefix"* ]] || continue
    release_path=${arg#"$prefix"}
    [[ $release_path =~ ^v[0-9]+\.[0-9]+\.[0-9]+(-pre)?/(stackpier-linux-amd64|SHA256SUMS)$ ]] || exit 22
    # The installer may also pass transport and retry options to curl.
    while [[ $# -gt 0 && $1 != -o ]]; do shift; done
    [[ $# -ge 2 ]] || { echo 'missing curl output path' >&2; exit 2; }
    cp -- "$RELEASES/$release_path" "$2"
    printf '%s\n' "$release_path" >> "$RELEASES/downloads"
    exit 0
done
echo 'unexpected Release download URL' >&2
exit 22
SH
chmod +x "$scratch/bin/curl"
install_version() {
    sudo env PATH="$scratch/bin:$PATH" RELEASES="$scratch/releases" \
        bash "$installer" "$@"
}

v1=$(sed -n "s/^release_version='\([^']*\)'$/\1/p" "$installer")
[[ $v1 =~ ^(v[0-9]+\.[0-9]+\.[0-9]+)(-pre)?$ ]] || die 'release installer has no valid embedded tag'
base=${BASH_REMATCH[1]}
suffix=${BASH_REMATCH[2]}
v2=${base}1${suffix}
bad_sum=${base}2${suffix}
bad_start=${base}3${suffix}
for version in "$v1" "$v2" "$bad_sum" "$bad_start"; do
    dir=$scratch/releases/$version
    mkdir "$dir"
    cp "$binary" "$dir/$asset"
    cp "$installer" "$dir/install.sh"
done
# ELF loaders ignore trailing bytes. Make the two working releases distinguishable.
printf '\n%s\n' "$v2" >> "$scratch/releases/$v2/$asset"
marker=install-test-data
journal_tag=stackpier-test-${scratch##*.}
cat > "$scratch/releases/$bad_start/$asset" <<SH
#!/bin/sh
set -e
if [ "\$1" = --probe-updater ] && [ "\$(id -u)" != 0 ]; then
    echo stackpier-update/1
    exit 0
fi
printf 'damaged\\n' > '$root/data/$marker.new'
mv -f '$root/data/$marker.new' '$root/data/$marker'
systemd-cat -t '$journal_tag' echo 'damaged fixture'
exit 1
SH
# Exercise both GNU checksum formats used by Linux and Windows publishers.
for version in "$v1" "$bad_sum"; do
    (cd "$scratch/releases/$version" && sha256sum --binary "$asset" install.sh > SHA256SUMS)
done
for version in "$v2" "$bad_start"; do
    (cd "$scratch/releases/$version" && sha256sum --text "$asset" install.sh > SHA256SUMS)
done
printf '\ncorrupt download\n' >> "$scratch/releases/$bad_sum/$asset"

# Retain the original key in a private fixture and use it against the live API at every stage.
assert_running() {
    local version=$1 pid
    systemctl is-active --quiet "$unit" || die "$unit is inactive after $version"
    [[ $(sudo cat "$root/VERSION") == "$version" ]] || die "expected installed version $version"
    pid=$(systemctl show --property=MainPID --value "$unit")
    [[ $pid =~ ^[1-9][0-9]*$ ]] || die 'missing systemd MainPID'
    sudo cmp "$scratch/releases/$version/$asset" "$root/stackpier"
    sudo cmp "$root/stackpier" "/proc/$pid/exe"
    sudo python3 - "$root/config.json" "$scratch/original-key" "$expected_host:$expected_port" "$expected_port" <<'PY'
import json
from pathlib import Path
import sys
import time
from urllib.error import URLError
from urllib.request import Request, urlopen

config = json.loads(Path(sys.argv[1]).read_text())
if config['listen_addr'] != sys.argv[3]:
    sys.exit('unexpected listen address')
key_file = Path(sys.argv[2])
key = config['master_key']
if not key or (key_file.exists() and key_file.read_text() != key):
    sys.exit('master_key missing or changed')
if not key_file.exists():
    key_file.write_text(key)

base = 'http://127.0.0.1:' + sys.argv[4] + '/api/v1/'
deadline = time.monotonic() + 15
while True:
    try:
        with urlopen(base + 'health', timeout=2) as response:
            if json.load(response)['data']['status'] != 'ok':
                sys.exit('unexpected health response')
        break
    except URLError:
        if time.monotonic() >= deadline:
            raise
        time.sleep(0.2)
request = Request(base + 'auth/verify', headers={'Authorization': 'Bearer ' + key})
with urlopen(request, timeout=2) as response:
    if json.load(response)['data']['valid'] is not True:
        sys.exit('original key failed authentication')
PY
}
assert_data() { sudo cmp "$scratch/original-data" "$root/data/$marker"; }
invocation() { systemctl show --property=InvocationID --value "$unit"; }

echo 'Fresh installation with port 8080 occupied'
install_version
assert_running "$v1"
sudo test -s "$root/data/stackpier.db"
printf 'original data %s\n' "$scratch" > "$scratch/original-data"
sudo cp "$scratch/original-data" "$root/data/$marker"

echo 'Same-version installation after changing the listen address'
expected_host=0.0.0.0
sudo python3 - "$root/config.json" "$expected_host:$expected_port" <<'PY'
import json
from pathlib import Path
import sys

path = Path(sys.argv[1])
config = json.loads(path.read_text())
config['listen_addr'] = sys.argv[2]
path.write_text(json.dumps(config))
PY
sudo systemctl restart "$unit"
before=$(invocation)
[[ -n $before ]] || die 'systemd did not report an invocation ID'
downloads=$(sudo stat -c %s "$scratch/releases/downloads")
install_version --version "$v1"
[[ $(sudo stat -c %s "$scratch/releases/downloads") == "$downloads" ]] || die 'same-version check downloaded a new binary'
[[ $(invocation) == "$before" ]] || die 'same-version installation restarted the service'
assert_running "$v1"
assert_data

echo 'Upgrade to a distinct working binary'
install_version --version "$v2"
assert_running "$v2"
assert_data
[[ -n $(sudo find "$root/backups" -mindepth 1 -print -quit) ]] || die 'missing upgrade backup'
# A stale snapshot from the successful upgrade must fail the rollback assertion.
printf 'data written after upgrading to %s\n' "$v2" >> "$scratch/original-data"
sudo cp "$scratch/original-data" "$root/data/$marker"

echo 'Checksum rejection keeps the running service invocation'
before=$(invocation)
[[ -n $before ]] || die 'systemd did not report an invocation ID'
if install_version --version "$bad_sum"; then die 'accepted corrupt download'; fi
for name in "$asset" SHA256SUMS; do
    sudo grep -Fxq "$bad_sum/$name" "$scratch/releases/downloads" || die "checksum test never downloaded $name"
done
[[ $(invocation) == "$before" ]] || die 'checksum failure restarted the service'
assert_running "$v2"
assert_data

echo 'Failed candidate startup restores the working binary and damaged data'
if install_version --version "$bad_start"; then die 'accepted failing candidate'; fi
sudo journalctl --sync
[[ $(sudo journalctl -b -t "$journal_tag" -o cat --no-pager) == *'damaged fixture'* ]] || die 'candidate did not write the damaged fixture'
assert_running "$v2"
assert_data
sudo test ! -e "$root/.pending-upgrade"
printf 'post-rollback write\n' >> "$scratch/original-data"
sudo cp "$scratch/original-data" "$root/data/$marker"
before=$(invocation)
install_version --version "$v2"
[[ $(invocation) == "$before" ]] || die 'rollback left a pending recovery'
assert_data

echo 'Interrupted recovery with missing VERSION and a previous boot ID'
snapshot=$(sudo find "$root/backups" -maxdepth 1 -type d -name "backup-$v2-*" -printf '%f\n')
sudo systemctl stop "$unit"
printf '%s\nprevious-boot\n' "$snapshot" | sudo tee "$root/.pending-upgrade" >/dev/null
sudo chmod 644 "$root/.pending-upgrade"
sudo rm "$root/VERSION"
sudo systemctl start "$unit"
if systemctl is-active --quiet "$unit"; then die 'pending candidate started after simulated reboot'; fi
downloads=$(sudo stat -c %s "$scratch/releases/downloads")
install_version --version "$v2"
[[ $(sudo stat -c %s "$scratch/releases/downloads") == "$downloads" ]] || die 'recovery required a download'
assert_running "$v2"
sudo test ! -e "$root/.pending-upgrade"
sudo cmp "$root/backups/$snapshot/data/$marker" "$root/data/$marker"
echo 'Installation black-box tests passed'
