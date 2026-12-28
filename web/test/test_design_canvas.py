"""Offline consistency check for the checked-in Open Artifacts workspace.

This verifies source structure and navigation, not native rendering or sync.
"""
import json
import re
from html.parser import HTMLParser
from pathlib import Path
import unittest

PROJECT = Path(__file__).resolve().parents[2] / "artifacts/stackpier-workload-and-backup-prototype/project"
RETIRED = {"Volumes.dc.html", "VolumeDetail.dc.html", "VolumeDelete.dc.html",
           "Detail.dc.html", "DeployPreview.dc.html", "Deployed.dc.html",
           "WorkloadListActual.dc.html", "WorkloadDetailActual.dc.html", "BackupPreview.dc.html",
           "ProgressUnknown.dc.html", "ProgressKnown.dc.html", "ProgressDone.dc.html", "Mobile.dc.html",
           "SettingsFlow.dc.html", "SettingsKey.dc.html", "SettingsDestination.dc.html", "SettingsWebhook.dc.html"}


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
        self.assertTrue({"storage", "files", "workload-detail"}.isdisjoint(pages))
        self.assertEqual(canvas["boards"]["WorkloadOverview.dc.html"]["page"], "workloads")
        self.assertEqual(canvas["boards"]["ServerFiles.dc.html"]["page"], "servers")
        for name, board in canvas["boards"].items():
            with self.subTest(board=name):
                self.assertIn(board["page"], pages)
                source = (PROJECT / name).read_text(encoding="utf-8")
                self.assertNotIn("服务器存储", source)
                self.assertNotIn("volumes-inventory", source)
                self.assertNotIn("viewbox=", source, "native SVG must retain case-sensitive viewBox")
                links = BoardLinks()
                links.feed(source)
                self.assertTrue(set(links.targets) <= boards, set(links.targets) - boards)
        server = (PROJECT / "ServerDetail.dc.html").read_text(encoding="utf-8")
        self.assertIn('href="ServerFiles.dc.html"', server)

    def test_one_current_workload_detail_layout(self):
        current = (
            "WorkloadOverview", "WorkloadWeb", "WorkloadBinary", "WorkloadService",
            "WorkloadTimer", "WorkloadOffline", "WorkloadDeployDoneActual",
            "WorkloadDeploy", "WorkloadEdit", "WorkloadLogs", "WorkloadRemove",
            "WorkloadBackup", "WorkloadBackupConfirm", "WorkloadAssignPlan",
            "WorkloadServicesTab", "WorkloadDeploymentsTab", "WorkloadLogsTab",
            "WorkloadBackupsTab", "MobileWorkloadOverview"
        )
        for board in current:
            with self.subTest(board=board):
                source = (PROJECT / (board + ".dc.html")).read_text(encoding="utf-8")
                self.assertIn('class="collection instance-panel workload-detail"', source)
                self.assertIn('role="tablist" aria-label="工作负载详情"', source)
                self.assertNotIn('class="panel resources-panel instance-panel"', source)
        main = (PROJECT / "Main.dc.html").read_text(encoding="utf-8")
        self.assertIn('href="WorkloadOverview.dc.html"', main)
        self.assertNotIn("v0.11.7", main)
        mobile = (PROJECT / "MobileWorkloadsActual.dc.html").read_text(encoding="utf-8")
        self.assertIn('href="MobileWorkloadOverview.dc.html"', mobile)
        self.assertIn('href="MobileWorkloadComparison.dc.html"', mobile)
        source = (PROJECT / "ServerDetail.dc.html").read_text(encoding="utf-8")
        self.assertEqual(source.count('href="ServerFiles.dc.html"'), 1)
        css = (PROJECT / "webui-layout.css").read_text(encoding="utf-8")
        self.assertIn(".workload-overview", css)
        self.assertNotIn("Source: web/src/workloads.css", css)
        self.assertNotIn("Source: web/src/mapping-targets.css", css)


    def test_one_current_settings_flow(self):
        for name in ("Settings", "MobileSettingsFlow"):
            with self.subTest(board=name):
                source = (PROJECT / (name + ".dc.html")).read_text(encoding="utf-8")
                self.assertIn('class="prefs"', source)
                self.assertIn('aria-label="设置分类"', source)
                self.assertIn("添加目的地", source)
                self.assertIn("添加 Webhook", source)
                self.assertIn("已定位到监控探测", source)
                self.assertNotIn('class="settings-page"', source)
        canvas = json.loads((PROJECT / "canvas.json").read_text(encoding="utf-8"))
        self.assertEqual(canvas["boards"]["Settings.dc.html"]["page"], "settings")
        self.assertEqual(canvas["boards"]["MobileSettingsFlow.dc.html"]["page"], "mobile")
        for board in canvas["boards"].values():
            if board["w"] == 390:
                self.assertNotEqual(board.get("expand"), "fill")
