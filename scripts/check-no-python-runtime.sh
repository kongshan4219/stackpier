#!/usr/bin/env bash
set -euo pipefail

# Check only production source/build/release inputs. Python-based development
# and isolated acceptance tools remain outside this allowlist by design.
root=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
cd "$root"

allowed_test_prefixes=(
  "internal/certificate/sync/remote_sync_test.py"
  "internal/certificate/sync/remote_sync.py"
  "internal/certificate/sync/remote_sync_test.py"
  "internal/certificate/sync/remote_fault_test.py"
  "web/test/"
)

is_allowed() {
  local path=$1 prefix
  for prefix in "${allowed_test_prefixes[@]}"; do
    [[ "$path" == "$prefix"* ]] && return 0
  done
  return 1
}

fail=0
while IFS= read -r -d '' path; do
  if ! is_allowed "$path"; then
    printf 'forbidden Python file in production scope: %s\n' "$path" >&2
    fail=1
  fi
done < <(find cmd internal scripts -type f -name '*.py' -print0)

for file in README.md AGENTS.md Makefile scripts/install.sh scripts/release.sh internal/certificate/sync/remote.go; do
  [[ -f "$file" ]] || continue
  while IFS= read -r line; do
    if [[ "$line" =~ (^|[^[:alnum:]_])(python3|python)([[:space:]]|$) ]]; then
      printf 'forbidden Python runtime reference in production file %s: %s\n' "$file" "$line" >&2
      fail=1
    fi
  done < "$file"
done

if (( fail )); then
  exit 1
fi
printf 'Python production boundary check passed; development/acceptance exceptions are explicit.\n'
