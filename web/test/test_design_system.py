"""Offline contrast and source/installed design-system consistency checks."""
import json
import re
import unittest
from pathlib import Path

ROOT = Path(__file__).resolve().parents[2]
DS = ROOT / "artifacts/stackpier-web-design-system/project"
COPY = ROOT / "artifacts/stackpier-workload-and-backup-prototype/project/ds/stackpier"
WEB = ROOT / "web/src"


def text(path):
    return path.read_text(encoding="utf-8")


def luminance(value):
    value = value.lstrip("#")
    if len(value) == 3:
        value = "".join(c * 2 for c in value)
    rgb = [int(value[i:i+2], 16) / 255 for i in (0, 2, 4)]
    linear = [v / 12.92 if v <= .04045 else ((v + .055) / 1.055)**2.4 for v in rgb]
    return sum(v * weight for v, weight in zip(linear, (.2126, .7152, .0722)))


def contrast(a, b):
    lo, hi = sorted((luminance(a), luminance(b)))
    return (hi + .05) / (lo + .05)


class DesignSystemTest(unittest.TestCase):
    def test_semantic_colors_and_contrast(self):
        data = json.loads(text(DS / "tokens.json"))
        tokens = {item["name"]: item["value"] for item in data["color"]["tokens"]}
        css = text(WEB / "styles.css")
        theme_blocks = [css.split(":root {", 1)[1].split("}", 1)[0],
                        css.split(':root[data-theme="dark"] {', 1)[1].split("}", 1)[0]]
        for theme, block in zip(("light", "dark"), theme_blocks):
            values = dict(re.findall(r"--([a-z-]+):\s*(#[0-9a-fA-F]+);", block))
            for color, by_theme in tokens.items():
                if isinstance(by_theme, dict):
                    self.assertEqual(values[color], by_theme[theme], (theme, color))
            for fg, backgrounds, minimum in (
                ("subtle", ("canvas", "surface", "sidebar", "soft"), 4.5),
                ("muted", ("canvas", "surface", "sidebar", "soft"), 4.5),
                ("interactive-border", ("canvas", "surface", "sidebar", "soft"), 3),
                ("accent-text", ("surface", "accent-soft"), 4.5),
                ("green", ("green-soft",), 4.5), ("blue", ("blue-soft",), 4.5),
                ("amber", ("amber-soft",), 4.5), ("red", ("red-soft",), 4.5),
            ):
                for bg in backgrounds:
                    self.assertGreaterEqual(contrast(values[fg], values[bg]), minimum, (theme, fg, bg))
            self.assertGreaterEqual(contrast("#fff", values["accent"]), 4.5)
        self.assertIn("border: 1px solid var(--interactive-border)", css)
        self.assertIn("--control:", css)  # decoration remains distinct

    def test_bundle_matches_current_shared_styles(self):
        base = text(WEB / "styles.css").replace('url("./stacks.svg")', 'url("../assets/Illustrations/stacks.svg")')
        expected = base.rstrip() + "\n\n" + text(WEB / "notifications.css").strip() + "\n"
        self.assertEqual(text(DS / "components/bundle.css"), expected)
        self.assertNotIn("volumes-dialog", expected)

    def test_installed_copy_and_preview_inventory(self):
        for path in COPY.rglob("*"):
            if path.is_file():
                source = DS / path.relative_to(COPY)
                self.assertTrue(source.is_file(), source)
                self.assertEqual(path.read_bytes(), source.read_bytes(), path)
        for component in ("Field", "DialogSheet", "Navigation", "Progress", "Toast"):
            for name in ("README.md", "preview.html"):
                self.assertTrue((DS / "components" / component / name).is_file(), component)
            self.assertTrue((COPY / "components" / component / "preview.html").is_file(), component)


if __name__ == "__main__":
    unittest.main()
