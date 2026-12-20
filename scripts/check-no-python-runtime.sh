#!/usr/bin/env bash
set -euo pipefail

root=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
cd "$root"

# This task removes obsolete Python residue, not functional Python executors.
# Keep a checked-in inventory so new Python files cannot silently appear.
allowed_python_files=(
  "internal/certificate/sync/remote_sync.py"
  "internal/workload/driver/backup_remote.py"
  "internal/workload/driver/project_compose.py"
  "internal/workload/driver/project_remote.py"
  "internal/workload/driver/project_restore.py"
  "scripts/coverage.py"
)

is_allowed() {
  local path=$1 item
  [[ "$path" == web/test/* ]] && return 0
  [[ "$path" == internal/*_test.py ]] && return 0
  [[ "$path" == scripts/*_test.py || "$path" == scripts/test-*.py ]] && return 0
  for item in "${allowed_python_files[@]}"; do
    [[ "$path" == "$item" ]] && return 0
  done
  return 1
}

fail=0
while IFS= read -r -d '' path; do
  if ! is_allowed "$path"; then
    printf 'unexpected Python file: %s\n' "$path" >&2
    fail=1
  fi
done < <(find cmd internal scripts web -type f -name '*.py' -print0)

# Production release inputs must not contain Python files. Test tools are checked
# separately through the explicit inventory above.
for path in bin/releases; do
  [[ -d "$path" ]] || continue
  if find "$path" -type f -name '*.py' -print -quit | grep -q .; then
    printf 'Python file found in release input: %s\n' "$path" >&2
    fail=1
  fi
done

# Catch obsolete update.py references without banning functional executors.
if grep -RIn --exclude-dir=.git --exclude='*.py' --exclude='check-no-python-runtime.sh' 'update\.py' README.md AGENTS.md docs Makefile scripts 2>/dev/null; then
  printf 'obsolete update.py reference found\n' >&2
  fail=1
fi

if (( fail )); then
  exit 1
fi
printf 'Python residue and release-boundary check passed.\n'
