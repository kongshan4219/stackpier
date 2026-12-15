#!/usr/bin/env bash
# Git Bash or Linux, no network or real system files.
set -euo pipefail
installer=$(dirname "$0")/install.sh
if grep -Eiq 'python|update[.]py' "$installer"; then
    echo 'Installer and systemd worker must run without Python' >&2
    exit 1
fi
scratch=$(mktemp -d)
trap 'rm -rf -- "$scratch"' EXIT
# Redirect the privileged bootstrap to an empty private directory.
sed 's/$EUID != 0/0 != 0/;s|/opt/.stackpier-install-|"$FIXTURE"/.stackpier-install-|;s|root=/opt/stackpier-server|root="$FIXTURE"/root|' "$installer" >"$scratch/bootstrap"
export FIXTURE=$scratch
installer=$scratch/bootstrap
mkdir "$scratch/bin"
export PATH="$scratch/bin:$PATH"
printf '#!/bin/sh\necho "Linux x86_64"\n' > "$scratch/bin/uname"
cat >"$scratch/asset" <<'SH'
#!/usr/bin/env bash
set -eu
[[ $1 == --stackpier-install-v1 ]]
grep -Fxq 'ExecStart=/opt/stackpier-server/stackpier-update --serve-update' stackpier-update@.service
grep -Fxq 'User=stackpier' stackpier.service
grep -Fxq 'SocketMode=0660' stackpier-update.socket
echo "verified $2"
SH
cat >"$scratch/bin/curl" <<'SH'
#!/usr/bin/env bash
set -eu
while [[ $1 != https://* ]]; do shift; done
echo "$1"
[[ $2 == -o && $1 == */"$3" ]]
if [[ $3 == SHA256SUMS ]]; then
    sha256sum --binary stackpier-linux-amd64 > "$3"
    case ${FAULT:-} in
        corrupt) echo bad >> stackpier-linux-amd64 ;;
        duplicate) sha256sum stackpier-linux-amd64 >> "$3" ;;
        missing) echo missing > "$3" ;;
        legacy) echo 'exit 0' > stackpier-linux-amd64; sha256sum stackpier-linux-amd64 > "$3" ;;
    esac
else
    cp "$FIXTURE/asset" "$3"
fi
SH
chmod +x "$scratch/bin/"*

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
mkdir -p "$scratch/root/data"
echo v0.7.0 > "$scratch/root/VERSION"
assert_downloads v0.6.1 "$installer" --version v0.6.1
echo 22ff81da-db82-4f96-90fd-4dca48803aff > "$scratch/root/data/.stackpier-backup-used"
if bash "$installer" --version v0.6.1 >"$scratch/output" 2>"$scratch/error" ||
    ! grep -q 'M7' "$scratch/error" || grep -q 'https://' "$scratch/output"; then
    echo 'Installer accepted a manual rollback after first backup use' >&2
    exit 1
fi
assert_downloads v0.7.1 "$installer" --version v0.7.1
for fault in corrupt duplicate missing legacy; do
    if FAULT=$fault bash "$scratch/install.sh" >"$scratch/output" 2>"$scratch/error"; then
        echo "Installer accepted $fault release" >&2
        exit 1
    fi
    ! grep -q verified "$scratch/output" || exit 1
done
echo 'Offline installer tests passed'
