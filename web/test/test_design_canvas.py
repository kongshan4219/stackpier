"""Offline consistency check for the checked-in Open Artifacts workspace.

This verifies source structure and navigation, not native rendering or sync.
"""
import json
import re
from html.parser import HTMLParser
from pathlib import Path
import unittest

PROJECT = Path(__file__).resolve().parents[2] / "artifacts/stackpier-workload-and-backup-prototype/project"
RETIRED = {"Volumes.dc.html", "VolumeDetail.dc.html", "VolumeDelete.dc.html"}


class BoardLinks(HTMLParser):
    def __init__(self):
        super().__init__()
        self.targets = []

    def handle_starttag(self, tag, attrs):
        for key, value in attrs:
            if key in ("href", "src", "data-href") and value and ".dc.html" in value:
                self.targets.append(re.split(r"[#?]", value)[0].removeprefix("./"))


class DesignCanvasTest(unittest.TestCase):
    def test_current_boards_and_links(self):
        canvas = json.loads((PROJECT / "canvas.json").read_text(encoding="utf-8"))
        boards = set(canvas["boards"])
        pages = {page["id"] for page in canvas["pages"]}
        self.assertEqual(boards, {f.name for f in PROJECT.glob("*.dc.html")})
        self.assertEqual(boards, set(canvas["order"]))
        self.assertEqual(len(boards), len(canvas["order"]))
        self.assertTrue(RETIRED.isdisjoint(boards))
        self.assertNotIn("storage", pages)
        for name, board in canvas["boards"].items():
            with self.subTest(board=name):
                self.assertIn(board["page"], pages)
                source = (PROJECT / name).read_text(encoding="utf-8")
                self.assertNotIn("服务器存储", source)
                self.assertNotIn("volumes-inventory", source)
                links = BoardLinks()
                links.feed(source)
                self.assertTrue(set(links.targets) <= boards, set(links.targets) - boards)
        server = (PROJECT / "ServerDetail.dc.html").read_text(encoding="utf-8")
        self.assertIn('href="ServerFiles.dc.html"', server)
