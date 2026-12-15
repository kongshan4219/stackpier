#!/usr/bin/env bash
# GitHub CLI fixture for test-publish.sh. Each release has its own state and assets.
set -euo pipefail
: "${PUBLISH_STATE:?run via test-publish.sh}"
events=$PUBLISH_STATE/events
releases=$PUBLISH_STATE/releases
repository=kongshan4219/stackpier
invalid() {
    printf 'Unsupported gh invocation (%s)\n' "$*" >> "$PUBLISH_STATE/mock-error"
    exit 64
}

if [[ $1 == api ]]; then
    shift
    endpoint='' query='' paginate=false host=$GH_HOST
    while (($#)); do
        case $1 in
            --hostname) host=${2:?}; shift ;;
            --paginate) paginate=true ;;
            --jq) query=${2:?}; shift ;;
            --*) invalid "$1" ;;
            *) endpoint=${1#/} ;;
        esac
        shift
    done
    [[ $host == github.com && $paginate == true && $endpoint == "repos/$repository/releases?per_page=100" ]] || invalid "api $host/$endpoint"
    # Evaluate the tag equality in the releases list filter using our on-disk records.
    tag_filter='\.tag_name[[:space:]]*==[[:space:]]*"([a-zA-Z0-9._-]+)"'
    [[ $query == *'.id'* && $query =~ $tag_filter ]] || invalid "--jq $query"
    tag=${BASH_REMATCH[1]}
    printf 'api %s\n' "$tag" >> "$events"
    if [[ -e $PUBLISH_STATE/fail-api ]]; then echo 'injected release query failure' >&2; exit 1; fi
    if [[ -f $releases/$tag/draft ]]; then printf '12345\n'; fi
    exit 0
fi

[[ $1 == release && $# -ge 3 ]] || invalid "$*"
action=$2 tag=$3
shift 3
[[ $tag =~ ^v[0-9]+\.[0-9]+\.[0-9]+(-pre)?$ ]] || invalid "release $action $tag"
printf '%s %s\n' "$action" "$tag" >> "$events"
release=$releases/$tag
repo='' draft=unset pre=unset latest=unset verify=false notes=false notes_file='' destination=.
files=() patterns=()
while (($#)); do
    case $1 in
        --repo|-R) repo=${2:?}; shift ;;
        --draft) draft=true ;;
        --draft=*) draft=${1#*=} ;;
        --prerelease=*) pre=${1#*=} ;;
        --latest=*) latest=${1#*=} ;;
        --verify-tag) verify=true ;;
        --title) shift ;;
        --generate-notes) notes=true ;;
        --notes-file) notes_file=${2:?}; shift ;;
        --dir|-D) destination=${2:?}; shift ;;
        --pattern|-p) patterns+=("${2:?}"); shift ;;
        -*) invalid "$action $1" ;;
        *) files+=("$1") ;;
    esac
    shift
done
if [[ $repo == "$repository" ]]; then repo=$GH_HOST/$repo; fi
[[ $repo == "github.com/$repository" ]] || invalid "release $action --repo $repo"
case $action in
    create)
        [[ $notes == true ]] || invalid 'missing --generate-notes'
        if [[ $verify == true ]]; then
            git --git-dir="$PUBLISH_REMOTE" show-ref --verify --quiet "refs/tags/$tag" || exit 1
        fi
        mkdir "$release"
        mkdir "$release/assets"
        if [[ -n $notes_file ]]; then cp -- "$notes_file" "$release/notes"; fi
        printf '%s\n' "$draft" > "$release/draft"
        printf 'draft=%s prerelease=%s verify-tag=%s\n' "$draft" "$pre" "$verify" > "$release/create-flags"
        for file in "${files[@]}"; do cp -- "$file" "$release/assets/"; done
        ;;
    download)
        [[ -d $release/assets ]] || exit 1
        mkdir -p "$destination"
        shopt -s nullglob
        for file in "$release/assets/"*; do
            name=${file##*/}
            if ((${#patterns[@]})); then
                matched=false
                for pattern in "${patterns[@]}"; do [[ $name != $pattern ]] || matched=true; done
                [[ $matched == true ]] || continue
            fi
            cp -- "$file" "$destination/$name"
        done
        if [[ -f $PUBLISH_STATE/corrupt ]]; then
            case $(< "$PUBLISH_STATE/corrupt") in
                binary) echo 'damaged in transit' >> "$destination/stackpier-linux-amd64" ;;
                manifest)
                    echo '# replaced in transit' >> "$destination/install.sh"
                    (cd "$destination" && sha256sum stackpier-linux-amd64 install.sh > SHA256SUMS)
                    ;;
                *) invalid 'unknown corruption fixture' ;;
            esac
            printf 'corrupted %s\n' "$tag" >> "$events"
        fi
        ;;
    edit)
        [[ -f $release/draft ]] || exit 1
        printf 'draft=%s prerelease=%s latest=%s\n' "$draft" "$pre" "$latest" > "$release/edit-flags"
        printf '%s\n' "$draft" > "$release/draft"
        if [[ $latest == true ]]; then printf '%s\n' "$tag" > "$PUBLISH_STATE/latest"; fi
        ;;
    *) invalid "release $action" ;;
esac
