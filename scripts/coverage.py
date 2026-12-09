"""Run from the repository root: python scripts/coverage.py [output-directory]."""

import argparse
import json
import os
from pathlib import Path
import subprocess


def output(*cmd):
    return subprocess.check_output(cmd, encoding="utf-8").strip()


def summarize(profile, packages):
    # Each test binary may report the same block. Count its statements once,
    # covered if *any* binary ran it (the same union as go tool cover).
    blocks = {}
    with profile.open(encoding="utf-8") as lines:
        for line in lines:
            if line.startswith("mode:"):
                continue
            span, weight, hits = line.split()
            key = (span, int(weight))
            blocks[key] = blocks.get(key, False) or int(hits) > 0
    rows = {}
    for (span, weight), hit in blocks.items():
        package = span.rsplit("/", 1)[0]
        row = rows.setdefault(package, [0, 0])
        row[0] += weight if hit else 0
        row[1] += weight
    if rows.keys() != packages.keys():
        raise SystemExit("go list/profile package mismatch: " +
                         ", ".join(sorted(rows.keys() ^ packages.keys())))
    rows["TOTAL"] = [sum(column) for column in zip(*rows.values())]
    print("covered   total  missed  coverage  package")
    for name in [*sorted(packages), "TOTAL"]:
        hit, total = rows[name]
        pct = f"{100 * hit / total:.1f}%" if total else "n/a"
        label = " (cross-package only)" if packages.get(name) == "no-test" else ""
        print(f"{hit:7} {total:7} {total-hit:7} {pct:>9}  {name}{label}")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("directory", nargs="?", type=Path, default=Path("bin/coverage"))
    directory = parser.parse_args().directory
    directory.mkdir(parents=True, exist_ok=True)
    profile = directory / "coverage.out"
    events = directory / "events.jsonl"
    html = directory / "coverage.html"

    print(output("go", "version"))
    env = output("go", "env", "-json", "GOOS", "GOARCH", "CGO_ENABLED", "GOFLAGS")
    print(env)
    if json.loads(env)["GOFLAGS"]:
        raise SystemExit("Full-suite default-build coverage requires empty GOFLAGS (no test filters or build tags).")
    compose = os.environ.get("STACKPIER_TEST_COMPOSE")
    print("Offline Compose:", output(compose, "version") if compose else "not configured")
    fmt = "{{.ImportPath}} {{if or .TestGoFiles .XTestGoFiles}}test{{else}}no-test{{end}}"
    packages = dict(line.split() for line in output("go", "list", "-f", fmt, "./...").splitlines())
    tested = [name for name in packages if packages[name] == "test"]
    # Don't leave a previous successful HTML beside a new failed run's events.
    html.unlink(missing_ok=True)
    with events.open("wb") as log:
        result = subprocess.run(["go", "test", "-json", "-count=1", "-coverpkg=./...",
                                 f"-coverprofile={profile}", *tested], stdout=log)
    if result.returncode:
        raise SystemExit(f"go test failed ({result.returncode}); see {events}")
    with events.open(encoding="utf-8") as log:
        for line in log:
            event = json.loads(line)
            if event["Action"] == "skip":
                print("SKIP", event["Package"], event.get("Test", ""))
    summarize(profile, packages)
    subprocess.run(["go", "tool", "cover", f"-html={profile}", "-o", html], check=True)
    print(f"HTML: {html}  |  profile: {profile}  |  test events: {events}")


if __name__ == "__main__":
    main()
