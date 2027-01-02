#!/usr/bin/env bash
# Run with bash scripts/test-publish.sh from Git Bash or Linux with GNU Make.
set -euo pipefail

source_root=$(cd -- "$(dirname -- "$0")/.." && pwd -P)
scratch=$(mktemp -d)
trap 'rm -rf -- "$scratch"' EXIT
# Inherited GIT_DIR, config overrides or Make flags could redirect fixture commands.
for variable in ${!GIT_@}; do unset "$variable"; done
unset MAKEFLAGS MAKEFILES GNUMAKEFLAGS MFLAGS CDPATH BASH_ENV WEB_DIR
export LC_ALL=C GIT_CONFIG_NOSYSTEM=1 GIT_CONFIG_GLOBAL="$scratch/gitconfig"
export GIT_ALLOW_PROTOCOL=file GIT_TERMINAL_PROMPT=0
# The installer always downloads from github.com, even on a maintainer's multi-host setup.
export GH_HOST=enterprise.invalid
export PATH="$scratch/tools:$PATH"
mkdir -p "$scratch/tools" "$scratch/seed"
touch "$GIT_CONFIG_GLOBAL"
production=https://github.com/kongshan4219/stackpier.git
version=v1.2.3
asset=stackpier-linux-amd64
fail() { printf 'FAIL %s\n' "$*" >&2; exit 1; }

# Snapshot the version-controlled Makefile from the working tree, including pending changes.
(
    cd "$scratch/seed"
    git init -q --template=
    git config user.name 'Publish Test'
    git config user.email 'publish@example.invalid'
    mkdir -p cmd/stackpier internal/webui scripts web
    echo 'package main' > cmd/stackpier/main.go
    touch internal/webui/embed.go go.mod go.sum
    echo 'committed UI' > web/index.html
    echo '{"name":"fixture","version":"1.0.0"}' > web/package.json
    echo '{"name":"fixture","lockfileVersion":3}' > web/package-lock.json
    cp "$source_root/Makefile" .
    cp "$source_root/scripts/install.sh" scripts/
    cp -R "$source_root/scripts/release-notes" scripts/
    git add .
    git commit -qm fixture
)
cp "$source_root/scripts/test-publish-gh.sh" "$scratch/tools/gh"
cat > "$scratch/tools/npm" <<'SH'
#!/usr/bin/env bash
set -eu
printf 'npm %s\n' "$*" >> "$PUBLISH_STATE/events"
if [[ $1 == ci ]]; then
    (cd ../.. && pwd -P) >> "$PUBLISH_STATE/workdirs"
    [[ $# == 2 && $2 == --include=dev && ! -e node_modules ]]
    grep -Fxq '{"name":"fixture","version":"1.0.0"}' package.json
    grep -Fxq '{"name":"fixture","lockfileVersion":3}' package-lock.json
    mkdir node_modules
    touch node_modules/dev-tool
    exit 0
fi
[[ $1 == run && $2 == build && -f node_modules/dev-tool ]]
while (($#)) && [[ $1 != --outDir ]]; do shift; done
mkdir -p "${2:?missing npm --outDir}"
cp index.html "$2/index.html"
SH
cat > "$scratch/tools/go" <<'SH'
#!/usr/bin/env bash
set -eu
printf 'go %s\n' "$*" >> "$PUBLISH_STATE/events"
case $1 in
    test)
        grep -Fxq 'package main' cmd/stackpier/main.go
        test -s internal/webui/dist/index.html
        if [[ -f $PUBLISH_STATE/interrupt ]]; then
            echo 'interrupt test' >> "$PUBLISH_STATE/events"
            kill -TERM "$$"
        fi
        ;;
    build)
        if [[ -f $PUBLISH_STATE/competing-package ]]; then
            pkg=$(< "$PUBLISH_STATE/competing-package")
            mkdir -p "$pkg/evidence"
            echo verified > "$pkg/evidence/check.log"
        fi
        while (($#)) && [[ $1 != -o ]]; do shift; done
        cp internal/webui/dist/index.html "${2:?missing go build -o}"
        ;;
    *) exit 2 ;;
esac
SH
chmod +x "$scratch/tools/"*

fixture() {
    mkdir -p "$PUBLISH_STATE/releases"
    touch "$PUBLISH_STATE/events"
    cp -R "$scratch/seed" "$case_dir/repo"
    cd "$case_dir/repo"
    git init -q --bare --template= "$PUBLISH_REMOTE"
    local remote_path
    remote_path=$(git -C "$PUBLISH_REMOTE" rev-parse --absolute-git-dir)
    git config --local "url.$remote_path.insteadOf" "$production"
    echo 'dirty backend' > cmd/stackpier/main.go
    echo 'dirty package' > web/package.json
    echo 'dirty lockfile' > web/package-lock.json
    mkdir web/node_modules
    touch web/node_modules/dev-tool
}

# The old Makefile would use this live checkout when WEB_DIR was inherited.
invoke() { WEB_DIR=web make "$@" > "$case_dir/make.log" 2>&1; }
publish() {
    local tag=$1 args=(publish "$version")
    if [[ $tag == "$version-pre" ]]; then args+=(test); fi
    invoke "${args[@]}"
}
reject() { if publish "$1"; then fail "accepted $1"; fi; }
event() { grep -Fxq -- "$*" "$PUBLISH_STATE/events" || fail "missing event '$*'"; }
no_release_writes() {
    if grep -Eq '^(create|upload|edit) ' "$PUBLISH_STATE/events"; then fail 'release write attempted'; fi
}
no_build_or_write() {
    [[ ! -e bin/releases ]] || fail 'created a package directory'
    if grep -Eq '^(npm|go) ' "$PUBLISH_STATE/events"; then fail 'build started'; fi
    no_release_writes
}
refs() { git "$@" for-each-ref --format='%(refname) %(objectname)' refs/tags; }

assert_package() {
    local tag=$1 pkg="bin/releases/$1" release="$PUBLISH_STATE/releases/$1" pre=false latest=true file
    if [[ $tag == "$version-pre" ]]; then pre=true; latest=false; fi
    local head
    head=$(git rev-parse HEAD)
    [[ $(git rev-parse "refs/tags/$tag^{commit}") == "$head" ]] || fail "wrong local commit for $tag"
    [[ $(git --git-dir="$PUBLISH_REMOTE" rev-parse "refs/tags/$tag^{commit}") == "$head" ]] || fail "wrong remote commit for $tag"
    local embedded
    embedded=$(< "$pkg/$asset")
    [[ $embedded == "$(git show "$head:web/index.html")" ]] || fail "$tag embedded '$embedded', expected UI from $head"
    grep -Fxq "release_version='$tag'" "$pkg/install.sh" || fail "installer in $pkg does not bind $tag"
    (cd "$pkg" && sha256sum -c SHA256SUMS) > "$case_dir/sums" || fail "invalid SHA256SUMS in $pkg"
    for file in "$asset" install.sh; do grep -Fxq "$file: OK" "$case_dir/sums" || fail "missing checksum for $file"; done
    for file in "$asset" install.sh SHA256SUMS; do cmp "$pkg/$file" "$release/assets/$file" || fail "wrong $tag attachment $file"; done
    [[ $(< "$release/create-flags") == "draft=true prerelease=$pre verify-tag=true" ]] || fail "wrong draft flags for $tag"
    [[ $(< "$release/edit-flags") == "draft=false prerelease=$pre latest=$latest" ]] || fail "wrong publication flags for $tag"
    [[ $(< "$release/draft") == false ]] || fail "$tag is still a draft"
    local lifecycle
    lifecycle=$(awk -v tag="$tag" '$2 == tag && $1 ~ /^(create|download|edit)$/ {print $1}' "$PUBLISH_STATE/events")
    [[ $lifecycle == $'create\ndownload\nedit' ]] || fail "unexpected release sequence for $tag: $lifecycle"
}

publish_pair() {
    local tag
    for tag in "$@"; do
        printf 'dirty UI for %s\n' "$tag" > web/index.html
        publish "$tag" || fail "could not publish $tag"
        event api "$tag"
        if [[ $tag == "$version" || -e $PUBLISH_STATE/latest ]]; then
            [[ $(< "$PUBLISH_STATE/latest") == "$version" ]] || fail "wrong Latest after $tag"
        fi
    done
    # Inspect both versions after the second publish to catch clobbered packages/assets.
    for tag in "$@"; do assert_package "$tag"; done
    [[ $(grep -Fxc 'npm ci --include=dev' "$PUBLISH_STATE/events") == 2 ]] || fail 'missing clean dependency install for each release'
    grep -Fxq 'dirty lockfile' web/package-lock.json || fail 'changed working lockfile'
    [[ -f web/node_modules/dev-tool ]] || fail 'changed working dependencies'
}

upgrade_notes() {
    local version=$1 expected=$2
    local notes="scripts/release-notes/$version.md" release="$PUBLISH_STATE/releases/$version"
    echo 'dirty notes' > "$notes"
    publish "$version" || fail "could not publish $version"
    assert_package "$version"
    git show "HEAD:$notes" | cmp - "$release/notes" || fail 'release notes differ from the tagged commit'
    grep -Fq "$expected" "$release/notes" || fail "missing expected release note for $version"
    if [[ $version == v0.7.0 ]]; then
        grep -Fq '备份文件以明文保存' "$release/notes" || fail 'missing plaintext warning'
    fi
}

interrupted_test() {
    touch "$PUBLISH_STATE/interrupt"
    reject "$version"
    event interrupt test
    no_release_writes
    [[ ! -e bin/releases/$version && -z $(refs) && -z $(refs --git-dir="$PUBLISH_REMOTE") ]] || fail 'published incomplete build'
}

competing_package() {
    local pkg="$PWD/bin/releases/$version"
    echo "$pkg" > "$PUBLISH_STATE/competing-package"
    reject "$version"
    [[ $(< "$pkg/evidence/check.log") == verified && ! -e $pkg/$asset && ! -e $pkg/assets ]] || fail 'merged into competing directory'
    no_release_writes
}

existing_package() {
    local pkg=bin/releases/$version
    mkdir -p "$pkg/evidence"
    echo original > "$pkg/$asset"
    echo verified > "$pkg/evidence/check.log"
    reject "$version"
    [[ $(< "$pkg/$asset") == original && $(< "$pkg/evidence/check.log") == verified ]] || fail 'changed existing package'
    [[ -z $(refs) && -z $(refs --git-dir="$PUBLISH_REMOTE") ]] || fail 'tagged over existing package'
    no_release_writes
}

missing_lockfile() {
    # A lockfile in the working tree cannot repair an incomplete commit.
    git rm -q --cached -f web/package-lock.json
    git commit -qm 'omit lockfile'
    reject "$version"
    no_release_writes
    [[ -z $(refs) && -z $(refs --git-dir="$PUBLISH_REMOTE") ]] || fail 'tagged a release without its lockfile'
}

corrupt_download() {
    local tag=$1
    printf '%s\n' "$2" > "$PUBLISH_STATE/corrupt"
    reject "$tag"
    event corrupted "$tag"
    (cd "bin/releases/$tag" && sha256sum -c SHA256SUMS) || fail 'lost verified local package'
    [[ $(< "$PUBLISH_STATE/releases/$tag/draft") == true ]] || fail 'corrupt release became public'
    if grep -q '^edit ' "$PUBLISH_STATE/events"; then fail 'attempted to publish damaged assets'; fi
}

duplicate_tag() {
    local where=$1 tag=$2
    if [[ $where == local ]]; then git tag "$tag"; else git push -q "$PUBLISH_REMOTE" "HEAD:refs/tags/$tag"; fi
    local before_local before_remote
    before_local=$(refs)
    before_remote=$(refs --git-dir="$PUBLISH_REMOTE")
    reject "$tag"
    no_build_or_write
    [[ ! -s $PUBLISH_STATE/events ]] || fail 'Git tag collision reached GitHub'
    [[ $(refs) == "$before_local" && $(refs --git-dir="$PUBLISH_REMOTE") == "$before_remote" ]] || fail 'changed existing tag state'
}

query_failure() {
    local which=$1 tag=$2
    if [[ $which == git ]]; then mv "$PUBLISH_REMOTE" "$case_dir/offline.git"; else touch "$PUBLISH_STATE/fail-api"; fi
    reject "$tag"
    no_build_or_write
    [[ -z $(refs) ]] || fail 'created local tag after failed query'
    if [[ $which == git ]]; then
        [[ ! -s $PUBLISH_STATE/events ]] || fail 'failed Git query reached GitHub'
        grep -Fq 'remote.git' "$case_dir/make.log" || fail 'missing failed remote lookup'
    else
        event api "$tag"
        [[ -z $(refs --git-dir="$PUBLISH_REMOTE") ]] || fail 'pushed tag after failed API query'
    fi
}

partial_remote_response() {
    # Fail the post-push query after returning the correct ref, as on a broken connection.
    export FIXTURE_GIT
    FIXTURE_GIT=$(type -P git)
    mkdir "$case_dir/tools"
    cat > "$case_dir/tools/git" <<'SH'
#!/usr/bin/env bash
set -eu
if [[ $1 == ls-remote ]]; then
    if [[ -f $PUBLISH_STATE/queried ]]; then
        "$FIXTURE_GIT" "$@"
        echo 'partial remote response' >> "$PUBLISH_STATE/events"
        exit 1
    fi
    touch "$PUBLISH_STATE/queried"
fi
exec "$FIXTURE_GIT" "$@"
SH
    chmod +x "$case_dir/tools/git"
    export PATH="$case_dir/tools:$PATH"
    reject "$version"
    event partial remote response
    no_release_writes
}

orphan_release() {
    local tag=$1 draft=$2 release="$PUBLISH_STATE/releases/$1"
    mkdir "$release"
    printf '%s\n' "$draft" > "$release/draft"
    reject "$tag"
    event api "$tag"
    no_build_or_write
    [[ $(< "$release/draft") == "$draft" && -z $(refs) && -z $(refs --git-dir="$PUBLISH_REMOTE") ]] || fail "changed orphan $tag or Git tags"
}

concurrent_push() {
    # Publish the exact object to the bare remote just after the local ref commits.
    mkdir -p .git/hooks
    cat > .git/hooks/reference-transaction <<'SH'
#!/usr/bin/env bash
set -eu
[[ $1 == committed ]] || exit 0
while read -r old new ref; do
    [[ $ref == refs/tags/* ]] || continue
    # Git runs this hook from the fixture checkout. Some launchers filter its environment.
    git push --quiet ../remote.git "$new:$ref"
    printf 'competitor %s\n' "$ref" >> ../state/events
done
SH
    chmod +x .git/hooks/reference-transaction
    reject "$version"
    event competitor "refs/tags/$version"
    [[ -n $(refs) && $(refs) == "$(refs --git-dir="$PUBLISH_REMOTE")" ]] || fail 'competing tag objects differ'
    no_release_writes
}

invalid_arguments() {
    local args
    for args in '' 'publish' "publish $version-pre" 'publish v1.2' "publish $version beta" \
        "publish test $version" "publish $version test extra" "publish $version test test" \
        "publish $version MODE=test" "publish $version WEB_DIR=web" "$version publish"; do
        local -a goals=()
        read -ra goals <<< "$args"
        if invoke "${goals[@]}"; then fail "accepted make $args"; fi
        [[ ! -s $PUBLISH_STATE/events ]] || fail "make $args reached external tools"
    done
    no_build_or_write
    [[ -z $(refs) && -z $(refs --git-dir="$PUBLISH_REMOTE") ]] || fail 'invalid goals created tags'
}

passed=0 failed=0
run_case() {
    local name=$1 case_dir="$scratch/$1" result
    shift
    export PUBLISH_STATE="$case_dir/state" PUBLISH_REMOTE="$case_dir/remote.git"
    # A subshell keeps errexit active inside each case while allowing the suite to continue.
    set +e
    (set -e; fixture; "$@"
        if [[ -f $PUBLISH_STATE/workdirs ]]; then
            while IFS= read -r work; do
                [[ $work != "$(pwd -P)/bin/releases/"* ]] || fail 'build snapshot inside release inputs'
                [[ ! -e $work ]] || fail "left build snapshot: $work"
            done < "$PUBLISH_STATE/workdirs"
        fi
    )
    result=$?
    set -e
    if [[ -s $PUBLISH_STATE/mock-error ]]; then cat "$PUBLISH_STATE/mock-error" >&2; result=1; fi
    if ((result == 0)); then
        printf 'PASS %s\n' "$name"
        passed=$((passed+1))
    else
        printf 'FAILED %s\n' "$name" >&2
        if [[ -f $case_dir/make.log ]]; then tail -12 "$case_dir/make.log" >&2; fi
        if [[ -s $PUBLISH_STATE/events ]]; then tail -12 "$PUBLISH_STATE/events" >&2; fi
        failed=$((failed+1))
    fi
}

run_case interrupted-test interrupted_test
run_case existing-package existing_package
run_case competing-package competing_package
run_case upgrade-notes upgrade_notes v0.6.0 '不允许回滚到 v0.6.0 之前的版本'
run_case backup-upgrade-notes upgrade_notes v0.7.0 '不能手动回滚到 v0.6.0'
run_case directory-browser-notes upgrade_notes v0.7.1 '点击面包屑可直接返回任意上级目录'
run_case template-workspace-notes upgrade_notes v0.7.2 '点击模板名称直接进入工作目录'
run_case certificate-management-notes upgrade_notes v0.8.0 '恢复历史版本会暂停自动续签'
run_case system-settings-notes upgrade_notes v0.8.1 '在侧边栏「系统 → 系统设置」中直接查看与修改'
run_case certificate-dns-notes upgrade_notes v0.8.2 '优先通过 Cloudflare DoH'
run_case certificate-sync-notes upgrade_notes v0.9.0 '不会重载或重启服务'
run_case cloudflare-dns-notes upgrade_notes v0.10.0 '无状态直连管理托管在 Cloudflare 的域名解析记录'
run_case credential-notes upgrade_notes v0.10.1 '服务器接口不再返回 SSH 凭据'
run_case compose-cert-notes upgrade_notes v0.10.2 '只读挂载单张证书目录'
run_case compose-state-notes upgrade_notes v0.10.3 '部署完成前再次检查每个容器'
run_case compose-cert-tree-notes upgrade_notes v0.10.4 '只读挂载整个证书根目录或其中任意层级的子目录'
run_case go-ssh-notes upgrade_notes v0.11.0 '不再依赖目标机上的 Python'
run_case stable-then-pre publish_pair "$version" "$version-pre"
run_case pre-then-stable publish_pair "$version-pre" "$version"
run_case missing-committed-lockfile missing_lockfile
run_case damaged-binary corrupt_download "$version" binary
run_case replaced-manifest corrupt_download "$version-pre" manifest
for tag in "$version" "$version-pre"; do
    for where in local remote; do run_case "$where-only-$tag" duplicate_tag "$where" "$tag"; done
done
run_case git-query-failure query_failure git "$version"
run_case api-query-failure query_failure api "$version-pre"
run_case partial-remote-response partial_remote_response
run_case orphan-draft orphan_release "$version-pre" true
run_case orphan-public orphan_release "$version" false
run_case concurrent-identical-tag concurrent_push
run_case invalid-arguments invalid_arguments
printf '%d passed, %d failed\n' "$passed" "$failed"
((failed == 0))
