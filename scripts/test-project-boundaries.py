"""Reproduce M6 L391, L427 and L504 without adding runtime hooks to the manager."""
import json
from pathlib import Path
import subprocess
import tempfile


def main():
    scripts = Path(__file__).resolve().parent
    source = scripts.parent / "internal/artifact"
    with tempfile.TemporaryDirectory() as temp:
        overlay = {}
        for filename, changes in {
            "projects.go": [
                ("func (p *Projects) acquire(name string) (func(), error) {",
                 """func (p *Projects) acquire(name string) (func(), error) {
    acquired := false
    defer func() {
        if acquired && gateHook != nil { gateHook(p, name) }
    }()"""),
                ("p.busy[id], p.busy[label] = true, true",
                 "p.busy[id], p.busy[label] = true, true\n\tacquired = true"),
            ],
            "history.go": [
                ("current, err := p.inspect(ctx, name)",
                 "if snapshotHook != nil { snapshotHook(p, name) }\n\tcurrent, err := p.inspect(ctx, name)"),
            ],
        }.items():
            original = source / filename
            modified = Path(temp) / filename
            text = original.read_text(encoding="utf8")
            for old, new in changes:
                if text.count(old) != 1:
                    raise ValueError(f"Review injection point in {filename}: {old}")
                text = text.replace(old, new)
            modified.write_text(text, encoding="utf8")
            overlay[str(original)] = str(modified)

        tests = scripts / "testdata/project-boundaries_test.go"
        overlay[str(source / "temporary_acceptance_test.go")] = str(tests)
        manifest = Path(temp) / "overlay.json"
        manifest.write_text(json.dumps({"Replace": overlay}), encoding="utf8")
        subprocess.run(["go", "test", "-race", "-overlay", str(manifest), "-run", "^TestAcceptance",
                        "-v", "-count=1", "./internal/artifact"], cwd=scripts.parent, check=True)


if __name__ == "__main__":
    main()
