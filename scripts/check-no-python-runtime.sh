#!/usr/bin/env bash
set -euo pipefail

root=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
cd "$root"

# All target-host workload, backup, restore, and certificate executors run in
# pure Go with zero Python runtime dependency. Only offline tooling/tests are
# permitted in the explicit inventory below.
allowed_python_files=(
  "scripts/coverage.py"
)

is_allowed() {
  local path=$1 item
  [[ "$path" == web/test/* ]] && return 0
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

# Production Go sources must not embed Python scripts or invoke Python runtimes.
if grep -REn --include='*.go' --exclude='*_test.go' 'go:embed.*\.py|python3|python -|project_(compose|remote|restore)\.py' cmd internal 2>/dev/null; then
  printf 'unexpected Python runtime dependency in Go production source\n' >&2
  fail=1
fi

# Production release inputs must not contain Python files. Test tools are checked
# separately through the explicit inventory above.
for path in bin/releases; do
  [[ -d "$path" ]] || continue
  if find "$path" -type f -name '*.py' -print -quit | grep -q .; then
    printf 'Python file found in release input: %s\n' "$path" >&2
    fail=1
  fi
done

# Catch obsolete update.py references.
if grep -RIn --exclude-dir=.git --exclude='*.py' --exclude='check-no-python-runtime.sh' 'update\.py' README.md AGENTS.md docs Makefile scripts 2>/dev/null; then
  printf 'obsolete update.py reference found\n' >&2
  fail=1
fi

if (( fail )); then
  exit 1
fi
printf 'Zero target-host Python runtime boundary check passed.\n'
