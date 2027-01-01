"""Check archive preparation and report aggregation without running Chrome."""
from pathlib import Path
import re
import tempfile
import unittest

from run import benchmark_cases, benchmark_pattern, install_browser_helper, summarize
from mixed_loading import summarize_rows


class BrowserHelperTests(unittest.TestCase):
    def setUp(self):
        temporary = tempfile.TemporaryDirectory()
        self.addCleanup(temporary.cleanup)
        self.archive = Path(temporary.name) / "chat_incremental_browser_test.go"
        self.source = Path(__file__).resolve().parents[3] / "web/templates/components" / self.archive.name
        self.prefix = "package components\n// revision-specific imports\n"
        self.tests = "func TestBrowserFunctional_IncrementalChatRendering(t *testing.T) { revisionTest() }\n"
        self.legacy = self.prefix + "func runIncrementalChatBrowser() { oldHooks() }\n" + self.tests

    def test_streaming_and_all_install_the_same_portable_helper(self):
        current = self.source.read_text()
        self.assertIn("withComponentPage(t, &incrementalBrowser", current)
        for suite in ("streaming", "all"):
            with self.subTest(suite=suite):
                self.archive.write_text(self.legacy)
                install_browser_helper(suite, self.archive, self.source)
                result = self.archive.read_text()
                self.assertTrue(result.startswith(self.prefix))
                self.assertTrue(result.endswith(self.tests))
                self.assertNotIn("oldHooks", result)
                self.assertNotIn("withComponentPage", result)
                self.assertNotIn("incrementalBrowser", result)
                for hook in ("--headless=new", "--remote-debugging-port=0", "OV_FRONTEND_PROFILE_SCRIPT",
                             "startTestBrowserProcess(t, cmd)", "waitForReport(outputPath, profilerDone)"):
                    self.assertIn(hook, result)
                self.archive.write_text(current)
                install_browser_helper(suite, self.archive, self.source)
                helper = result[len(self.prefix):-len(self.tests)]
                updated = self.archive.read_text()
                self.assertIn(helper, updated)
                self.assertIn("func TestBrowserComponent_IncrementalChatRendering(", updated)
                self.assertNotIn("func TestBrowserFunctional_IncrementalChatRendering(", updated)

    def test_other_suites_keep_revision_helper(self):
        self.archive.write_text(self.legacy)
        for suite in ("timing", "memory", "preview"):
            install_browser_helper(suite, self.archive, self.source)
            self.assertEqual(self.archive.read_text(), self.legacy)

    def test_missing_boundary_fails_before_rewriting_archive(self):
        self.archive.write_text(self.legacy)
        broken = self.archive.with_name("broken.go")
        broken.write_text(self.source.read_text().replace("// END shared incremental browser", ""))
        with self.assertRaisesRegex(ValueError, "shared incremental browser block"):
            install_browser_helper("all", self.archive, broken)
        self.assertEqual(self.archive.read_text(), self.legacy)


class SummaryTests(unittest.TestCase):
    def test_all_cases_select_one_dedicated_performance_fixture(self):
        fixtures = [name for path in Path(__file__).parent.glob("*.go.txt")
                    for name in re.findall(r"^func (Test\w+)\(", path.read_text(), re.MULTILINE)]
        cases = benchmark_cases("all", "compact")
        self.assertEqual(len(cases), 36)
        for case in cases:
            parent, *children = benchmark_pattern(case).split("/")
            matches = [name for name in fixtures if re.fullmatch(parent, name)]
            self.assertEqual(len(matches), 1, case)
            self.assertTrue(matches[0].startswith("TestBrowserPerformance_"))
            self.assertEqual(children, [f"^{part}$" for part in case.split("/")[1:]])

    def test_streaming_cases_are_separate_by_content_mode_and_size(self):
        cases = benchmark_cases("streaming", "both")
        self.assertEqual(len(cases), 60)
        self.assertEqual(len(set(cases)), 60)
        self.assertIn("TestFrontendBenchmarkStreaming/full/mixed/1024", cases)
        self.assertEqual(benchmark_cases("streaming", "compact", "text-only", 64),
                         ["TestFrontendBenchmarkStreaming/compact/text-only/64"])
        self.assertEqual(len(benchmark_cases("memory", "both")), 8)
        self.assertEqual(len(benchmark_cases("streaming", "full", "markdown-all", 64)), 7)


    def test_http_render_outcomes_are_not_numeric_medians(self):
        summary = summarize_rows([
            {"updateMS": 50, "updateRenderOutcome": "rendered", "splitRenderOutcome": "rendered"},
            {"updateMS": 30000, "updateRenderOutcome": "cancelled", "splitRenderOutcome": "rendered"},
        ])
        self.assertEqual(summary["medians"], {"updateMS": 15025})
        self.assertEqual(summary["render_outcomes"]["updateRenderOutcome"],
                         {"cancelled": 1, "rendered": 1})
        self.assertEqual(summary["render_outcomes"]["splitRenderOutcome"], {"rendered": 2})
        self.assertEqual(summarize_rows([])["medians"], {})

    def test_each_run_uses_its_own_empty_baseline(self):
        mib = 1048576
        samples = []
        for baseline, delta in [(10, 2), (20, 4), (30, 3)]:
            samples.append({"variant": "candidate", "case": "Memory/full/tools", "rows": [
                {"label": "empty", "size": 0, "heap": baseline * mib, "rss": baseline * mib},
                {"label": "updated", "size": 5000, "heap": (baseline + delta) * mib,
                 "rss": (baseline + delta) * mib, "peakRSS": (baseline + delta + 5) * mib},
            ]})
        updated = next(row for row in summarize(samples) if row["phase"] == "updated")
        self.assertEqual(updated["metrics"]["heapMiBAboveEmpty"],
                         {"median": 3, "min": 2, "max": 4, "samples": 3})
        self.assertEqual(updated["metrics"]["peakRSSMiBAboveEmpty"]["median"], 8)

    def test_preview_updates_are_reduced_per_run_and_phases_stay_separate(self):
        samples = [{"variant": "baseline", "case": "Preview/compact", "rows": [
            {"label": "updated", "size": 200, "updates": [1, 100, 3]},
            {"label": "expanded-update", "size": 200, "updates": [9]},
        ]}, {"variant": "baseline", "case": "Preview/compact", "rows": [
            {"label": "updated", "size": 200, "updates": [5, 5, 99]},
        ]}]
        rows = {row["phase"]: row for row in summarize(samples)}
        self.assertEqual(rows["updated"]["metrics"]["updateMS"]["median"], 4)
        self.assertEqual(rows["updated"]["metrics"]["updateMS"]["samples"], 2)
        self.assertEqual(rows["expanded-update"]["metrics"]["updateMS"]["median"], 9)


if __name__ == "__main__":
    unittest.main()
