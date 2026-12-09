# 在 .211 的一次性 systemd 客体内验收安装器

实测环境为 `192.168.5.211`，Debian 13（trixie）amd64、systemd 257、cgroup v2、合并的 `/usr`，宿主服务在 `.211:8080`。本流程只连接 `.211`，避开其他测试使用的 `18082` 和 `.213`。客体使用宿主内核、独立可写的根文件系统和私有网络。无需 KVM、Docker、宿主安装软件包或修改防火墙。以下 Debian 包版本、镜像、目录布局和健康检查地址按 `.211` 的实测环境固定；`.213` 未验证。

## 1. 从开发机传入固定版本

在 StackPier 仓库根目录用 Bash 执行。将实测版本 `v0.0.6` 的三个 Release 附件放在 `bin/releases/v0.0.6/`。测试脚本取自实测提交 `e32e5f2`。SSH 使用已信任的主机密钥和交互式认证。保留打印出的本轮目录，断线后凭它清理。下面用 SSH/SCP 代替实测时的 Paramiko SSH/SFTP，传入同一组文件。

```bash
set -euo pipefail
host=root@192.168.5.211
sshopt=(-o StrictHostKeyChecking=yes)
release=bin/releases/v0.0.6
commit=e32e5f2ef876c6f55e4cb9f0a60d70e00a6b9339
helper_dir=$(mktemp -d)
trap 'rm -f -- "$helper_dir/test-install.sh"; rmdir -- "$helper_dir"' EXIT
git show "$commit:scripts/test-install.sh" > "$helper_dir/test-install.sh"
echo "16744ba00a36f9b711a450939cb634d43d201a2f7b372e83347ca25baf8d531c  $helper_dir/test-install.sh" | sha256sum -c -
(
  cd "$release"
  sha256sum -c SHA256SUMS
  sha256sum -c <<'EOF'
a1466d0516b04e5612b8819301b8ed925f5aa2afff63d138f0c5bdb6b27319fc  stackpier-linux-amd64
6095f78bb10f2c8e22e217e946fa65cc59d496e899affc221730479738db460e  install.sh
EOF
)
d=$(ssh "${sshopt[@]}" "$host" 'umask 077; mktemp -d /var/tmp/sp-install-bb.XXXXXXXX')
[[ $d =~ ^/var/tmp/sp-install-bb\.[[:alnum:]]{8}$ ]]
printf '本轮目录 %s\n' "$d"
scp "${sshopt[@]}" "$helper_dir/test-install.sh" "$release"/{SHA256SUMS,install.sh,stackpier-linux-amd64} "$host:$d/"
ssh "${sshopt[@]}" -t "$host" "cd '$d' && exec bash --noprofile --norc"
```

## 2. 在 .211 记录基线并构造客体

以下各段在刚打开的 **宿主 root Bash** 中顺序运行，当前目录一直保持为本轮目录。首次进入时保存基线；中断后直接转到第 4 节，避免覆盖基线。

```bash
set -euo pipefail
d=$PWD
g=$d/guest
name=spbb-${d##*.}; name=${name,,}
unit=$name.service
[[ $d =~ ^/var/tmp/sp-install-bb\.[[:alnum:]]{8}$ ]]
test "$(uname -sm)" = 'Linux x86_64'
test "$(stat -fc %T /sys/fs/cgroup)" = cgroup2fs
test ! -e before
cat > host-state <<'EOF'
set -euo pipefail
r=/opt/stackpier-server
systemctl is-active --quiet stackpier.service
systemctl show stackpier.service -p ActiveState -p InvocationID -p MainPID
cat "$r/VERSION"
sha256sum "$r/config.json" "$r/stackpier"
for f in .pending-upgrade .installing; do test ! -e "$r/$f" && test ! -L "$r/$f" || exit 1; done
health=$(curl --noproxy '*' -fsS --max-time 5 -w '\n%{http_code}' http://192.168.5.211:8080/api/v1/health)
test "${health##*$'\n'}" = 200
python3 -c 'import json,sys; sys.exit(json.load(sys.stdin)["data"]["status"] != "ok")' <<< "${health%$'\n'*}"
echo 'HTTP 200 health=ok'
EOF
bash host-state | tee before.tmp
mv before.tmp before
# 归档包固定 SHA-256；仅在本轮目录解包，不运行包维护脚本。
curl -fLsS --max-time 60 'http://mirrors.163.com/debian/pool/main/s/systemd/systemd-container_257.13-1%7edeb13u1_amd64.deb' -o systemd-container.deb
curl -fLsS --max-time 60 'https://snapshot.debian.org/archive/debian/20260914T000000Z/pool/main/s/sudo/sudo_1.9.16p2-3+deb13u2_amd64.deb' -o sudo.deb
sha256sum -c <<'EOF'
b4872b189204a8a3fcd2203d7b225cf623c3fe4c5e23abfe33296c0bf5000ee2  systemd-container.deb
4f926f8f0704575158a90135713977f98f7d50d185969d9a8a405cdce5e3e50c  sudo.deb
EOF
dpkg-deb -x systemd-container.deb tools
tools/usr/bin/systemd-nspawn --version | head -1
```

`systemd-nspawn` 使用宿主已安装的匹配库。根文件系统来自 `.211` 已安装的 `/usr` 程序和库的独立副本。账号库从 Debian `base-passwd` 模板生成，`sudo` 从上面校验过的包解入客体。`/opt`、`/run`、`/var` 和 machine ID 均从空状态开始。

```bash
mkdir "$g"
(
  cd "$g"
  mkdir -p etc/{systemd/system,nsswitch.d,pam.d,default} root/bb/v0.0.6 run sys proc dev opt home mnt srv var/{lib,log,tmp,cache} tmp usr
  chmod 1777 tmp var/tmp
  cp -a /bin /sbin /lib /lib64 .
  tar -C / --exclude=usr/lib/modules --exclude=usr/lib/firmware --exclude=usr/share/doc --exclude=usr/share/man --exclude=usr/lib/debug \
    -cf - usr/bin usr/sbin usr/lib usr/lib64 usr/libexec usr/share | tar -xf -
  cp /usr/share/base-passwd/passwd.master etc/passwd
  cp /usr/share/base-passwd/group.master etc/group
  cp /etc/{login.defs,os-release,debconf.conf} etc/
  cp /etc/pam.d/{common-*,other} etc/pam.d/
  cp -a /etc/alternatives etc/
  ln -s /run var/run
  touch etc/machine-id
  printf 'passwd: files systemd\ngroup: files systemd\nshadow: files\nhosts: files\n' > etc/nsswitch.conf
  printf '127.0.0.1 localhost %s\n::1 localhost\n' "$name" > etc/hosts
  awk -F: '{print $1 ":!:20000:0:99999:7:::"}' etc/passwd > etc/shadow
  chmod 600 etc/shadow
  dpkg-deb -x ../sudo.deb .
)
bb=$g/root/bb
mv test-install.sh "$bb/"
mv SHA256SUMS install.sh stackpier-linux-amd64 "$bb/v0.0.6/"
(cd "$bb/v0.0.6" && sha256sum -c SHA256SUMS)
```

## 3. 启动、核实隔离并运行测试

客体自己的 `spbb.service` 等待 `go` 文件。只有宿主确认 PID 1 的根目录、命名空间、回环网卡和套接字后才放行。

```bash
cat > "$g/etc/systemd/system/spbb.target" <<'EOF'
[Unit]
Description=Installer test guest
Requires=basic.target spbb.service
After=basic.target
EOF
cat > "$g/etc/systemd/system/spbb.service" <<'EOF'
[Unit]
Description=Installer black box
After=basic.target systemd-journald.service
[Service]
Type=oneshot
TimeoutStartSec=8min
WorkingDirectory=/root/bb
ExecStart=/bin/bash /root/bb/run
StandardOutput=file:/root/bb/output
StandardError=inherit
EOF
cat > "$bb/run" <<'EOF'
set -eu
trap 'echo $? > /root/bb/status' EXIT
while ! test -e go; do sleep 1; done
test "$(</proc/1/comm)" = systemd
systemd-detect-virt --container
ip -br link
cat /proc/1/cgroup
test ! -S /run/docker.sock
cd v0.0.6
sha256sum -c SHA256SUMS
bash ../test-install.sh --disposable-vm stackpier-linux-amd64 install.sh
EOF
systemd-run --unit="$unit" --collect -p Delegate=yes -p TasksMax=384 -p MemoryMax=512M -p CPUQuota=75% \
  -- "$d/tools/usr/bin/systemd-nspawn" -D "$g" -M "$name" --settings=no --boot --register=no --keep-unit \
  --private-network --private-users=pick --private-users-ownership=chown --link-journal=no \
  --resolv-conf=off --timezone=off --console=pipe systemd.unit=spbb.target
cg=/sys/fs/cgroup/system.slice/$unit
for ((i=0; i<60; i++)); do test ! -f "$bb/output" || break; sleep 1; done
test -f "$bb/output"
init=$(find "$cg" -path '*/init.scope/cgroup.procs' -exec head -1 {} \;)
[[ $init =~ ^[1-9][0-9]*$ && $(</proc/$init/comm) == systemd ]]
for n in net cgroup user pid mnt; do
  h=$(readlink /proc/1/ns/"$n"); v=$(readlink /proc/"$init"/ns/"$n")
  printf '%s host=%s guest=%s\n' "$n" "$h" "$v"
  test "$h" != "$v"
done
cat /proc/"$init"/uid_map
r=/proc/$init/root
test "$r" -ef "$g"
test "$(ls -1 "$r/sys/class/net")" = lo
test ! -S "$r/run/docker.sock"
test ! "$r/run/systemd" -ef /run/systemd
test ! -e "$r/opt/stackpier-server"
touch "$bb/go"
for ((i=0; i<480; i++)); do test ! -s "$bb/status" || break; sleep 1; done
tail -40 "$bb/output"
test "$(<"$bb/status")" = 0
grep -Fx 'Installation black-box tests passed' "$bb/output"
```

实测通过首次安装避让 `8080`（选中 `8081`）、更改监听地址后的同版本幂等、升级、校验失败、启动失败后的数据回滚，以及缺失 `VERSION` 的中断恢复。脚本在客体内用本地文件模拟 Release 下载，升级候选由 `v0.0.6` 构造，跨启动恢复用旧 boot ID 模拟。实际执行了 systemd 启停、健康检查和原始密钥鉴权。输出中的校验失败与启动超时是故障用例的预期结果。

## 4. 成功、失败或断线后的回收与宿主复验

重新连接时用 `ssh -o StrictHostKeyChecking=yes root@192.168.5.211`，再 `cd` 到第 1 节打印的**完整目录**。在宿主运行下段。若需诊断，先查看 `guest/root/bb/output`；启动日志可在下段计算出 `unit` 后用 `journalctl -u "$unit"` 读取。本段也适用于只传了一部分文件或客体启动失败的情况。停止单元前核对实际执行路径；cgroup 或挂载仍占用时，命令会在删除前退出，保留现场供核对。

```bash
set -euo pipefail
d=$PWD
[[ $d =~ ^/var/tmp/sp-install-bb\.[[:alnum:]]{8}$ && $(realpath -e "$d") == "$d" ]]
[[ $(stat -c %u:%a -- "$d") == 0:700 ]]
name=spbb-${d##*.}; name=${name,,}
unit=$name.service
cg=/sys/fs/cgroup/system.slice/$unit
load=$(systemctl show "$unit" -p LoadState --value || true)
case "$load" in
  loaded)
    [[ $(systemctl show "$unit" -p ExecStart --value) == *"path=$d/tools/usr/bin/systemd-nspawn ;"* ]]
    systemctl stop "$unit" ;;
  not-found) ;;
  *) echo "请核查 $unit 的 LoadState=$load" >&2; exit 1 ;;
esac
for ((i=0; i<30; i++)); do test -d "$cg" || break; sleep 1; done
test ! -e "$cg"
test "$(systemctl show "$unit" -p LoadState --value || true)" = not-found
mounts=$(findmnt -rn -o TARGET)
if grep -F -- "$d" <<< "$mounts"; then exit 1; fi
# 把基线和只读检查函数留在当前 shell，可在删除临时目录后逐项比较。
if test -f before; then baseline=$(<before); host_check=$(<host-state); fi
cd /var/tmp
rm -rf --one-file-system -- "$d"
test ! -e "$d"
if [[ -v baseline ]]; then
  after=$(bash -c "$host_check")
  diff -u <(printf '%s\n' "$baseline") <(printf '%s\n' "$after")
  printf '%s\n' "$after"
else
  systemctl show stackpier.service -p ActiveState -p InvocationID -p MainPID
  curl --noproxy '*' -fsS --max-time 5 -w '\nHTTP %{http_code}\n' http://192.168.5.211:8080/api/v1/health
fi
```

实测收尾时专属单元为 `not-found/inactive`，其 cgroup、四个余留进程、挂载和本轮目录均已回收。宿主前后均为 `v0.0.6`、MainPID `3779`、InvocationID `f1e1ccba69af40418ba91831c37ab8dd`；配置 SHA-256 为 `1b1c3951d040d6d8eaf5d0005c4a5dac65fd8330f7df534aca2ab667fa4c6978`，健康检查为 HTTP `200`、`ok`。复跑以当轮基线为准。
