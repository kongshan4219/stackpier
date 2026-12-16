#!/usr/bin/env bash
# Standalone release asset. The matching Go binary owns installation and recovery.
set -euo pipefail

write_units() {
cat >stackpier.service <<'UNIT'
[Unit]
Description=StackPier backend
After=network.target

[Service]
User=stackpier
Group=stackpier
WorkingDirectory=/opt/stackpier-server
ExecCondition=/bin/sh -c 'test ! -e .pending-upgrade || grep -Fqx -f /proc/sys/kernel/random/boot_id .pending-upgrade'
ExecStart=/opt/stackpier-server/stackpier
Restart=on-failure
RestartSec=3
UMask=0077

[Install]
WantedBy=multi-user.target
UNIT
cat >stackpier-update@.service <<'UNIT'
[Unit]
Description=StackPier system update

[Service]
ExecStart=/opt/stackpier-server/stackpier-update --serve-update
StandardInput=socket
StandardOutput=journal
StandardError=journal
UMask=0077
UNIT
cat >stackpier-update.socket <<'UNIT'
[Unit]
Description=StackPier local update requests

[Socket]
ListenStream=/opt/stackpier-server/update.sock
Accept=yes
SocketUser=root
SocketGroup=stackpier
SocketMode=0660
RemoveOnStop=yes

[Install]
WantedBy=sockets.target
UNIT
}

download() {
    local name=$1 limit=$2 size
    curl -q -fsSL --proto '=https' --proto-redir '=https' --connect-timeout 10 \
        --max-time 180 --max-filesize "$limit" --retry 2 \
        "https://github.com/kongshan4219/stackpier/releases/download/$version/$name" -o "$name"
    size=$(stat -c %s "$name")
    (( size > 0 && size <= limit ))
}

local_installer() {
    local exe=$root/stackpier-update
    [[ ! -L $root && ! -L $exe && -f $exe &&
       $(stat -c %u:%a "$root") == 0:755 && $(stat -c %u:%a "$exe") == 0:755 ]] &&
        LC_ALL=C grep -aFq -- "$mode" "$exe"
}

# A release number alone cannot establish which storage format a candidate
# understands. Refuse a legacy executable before it gets access to the data.
require_certificate_reader() {
    if [[ -e $root/data/.certificate.key || -L $root/data/.certificate.key ||
          -e $root/data/cert || -L $root/data/cert ]] &&
       ! LC_ALL=C grep -aFq -- 'certificate_file_operations' "$1"; then
        echo '目标程序无法核实证书数据，禁止切换。' >&2
        exit 1
    fi
}

install_stackpier() {
# The local package build stamps the tag so the installer downloads its matching binary.
release_version=''
    local mode=--stackpier-install-v1 version root=/opt/stackpier-server
    if [[ $# == 0 && -n $release_version ]]; then set -- --version "$release_version"; fi
    if [[ ${1:-} == --apply-update ]]; then mode=$1; shift; fi
    if [[ $# != 2 || $1 != --version || ! $2 =~ ^v[0-9]+\.[0-9]+\.[0-9]+(-pre)?$ ]]; then
        echo 'error: --version vX.Y.Z 或 vX.Y.Z-pre' >&2
        return 2
    fi
    version=$2
    if [[ $(uname -sm) != 'Linux x86_64' || $EUID != 0 ]]; then
        echo '请在 Linux amd64 上使用 sudo 安装' >&2
        return 1
    fi
    # A pending transaction must still be able to resume automatic recovery.
    if [[ ( -e $root/data/.stackpier-backup-used || -L $root/data/.stackpier-backup-used ) &&
          ( $version =~ ^v0+[.]0*[0-6][.] || $version == v0.7.0-pre ) ]] &&
       ! [[ -f $root/.pending-upgrade && ! -L $root/.pending-upgrade &&
           $(head -n 1 "$root/.pending-upgrade") == "backup-$version-"???????? ]]; then
        echo '已使用 M7 业务备份，禁止手动回滚至不兼容的旧版本。' >&2
        return 1
    fi
    if [[ -f $root/VERSION && ! -L $root/VERSION ]]; then
        local installed
        installed=$(<"$root/VERSION")
        if [[ $installed =~ ^v0\.[0-5]\. || $installed == v0.6.0-pre ]]; then
            if [[ ! $version =~ ^v0\.[0-5]\. && $version != v0.6.0-pre ]]; then
                echo '警告：v0.6.0 跨版本升级将迁移项目模板到 UUID 目录。升级成功后不能回滚到旧版。请先完整备份平台数据和项目模板。' >&2
            fi
        elif [[ $version =~ ^v0\.[0-5]\. || $version == v0.6.0-pre ]] &&
             ! [[ -f $root/.pending-upgrade && $(head -n 1 "$root/.pending-upgrade") == "backup-$version-"???????? ]]; then
            echo 'v0.6.0 跨版本升级后禁止回滚至旧版。' >&2
            return 1
        fi
    fi
    umask 077
    if [[ $mode == --apply-update ]]; then
        # Called only in the private staging directory of the running supervisor.
        [[ $version == "$release_version" && $PWD == "$root"/.download-* ]]
        [[ $(stat -c %u:%a .) == 0:700 && -f "$root/.pending-upgrade" ]]
        require_certificate_reader ./stackpier-linux-amd64
        write_units
        "$root/stackpier-update" --apply-update "$version"
        # The parent may still be the M6 updater. The new, installed worker
        # knows whether the default business directory may be provisioned.
        "$root/stackpier-update" --prepare-backup-storage "$version"
        return
    fi

    stage=$(mktemp -d /opt/.stackpier-install-XXXXXXXX)
    trap 'rm -rf -- "$stage"' EXIT
    cd "$stage"
    local asset=stackpier-linux-amd64 installer=./stackpier-linux-amd64 line count=0 hash
    # A same-version check or interrupted recovery must work offline.
    if local_installer && {
        [[ ! -e $root/.pending-upgrade && -f $root/VERSION && $(<"$root/VERSION") == "$version" ]] ||
        [[ -f $root/.pending-upgrade && $(head -n 1 "$root/.pending-upgrade") == "backup-$version-"???????? ]];
    }; then
        write_units
        "$root/stackpier-update" "$mode" "$version"
        return
    fi
    download "$asset" 268435456
    download SHA256SUMS 65536
    hash=$(sha256sum "$asset")
    while IFS= read -r line || [[ -n $line ]]; do
        line=${line%$'\r'}
        if [[ ${line:64} == "  $asset" || ${line:64} == " *$asset" ]]; then
            [[ ${line:0:64} == "${hash:0:64}" ]] || { echo 'Release SHA-256 校验失败' >&2; return 1; }
            (( ++count ))
        fi
    done <SHA256SUMS
    [[ $count == 1 ]] || { echo '缺少唯一的程序校验值' >&2; return 1; }
    require_certificate_reader "$asset"
    chmod 755 "$asset"
    # Legacy web binaries ignore unknown options. Never launch one as the installer.
    if ! LC_ALL=C grep -aFq -- "$mode" "$asset"; then
        local_installer
        installer=$root/stackpier-update
    fi
    write_units
    "$installer" "$mode" "$version"
}

install_stackpier "$@"
