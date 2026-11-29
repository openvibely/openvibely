"""CPU accounting checks independent of Chrome and host timing."""
import unittest

from cpu_usage import CPUUsage, chrome_processes, cpu_seconds
from run import summarize


class CPUUsageTests(unittest.TestCase):
    def test_portable_cpu_time(self):
        self.assertEqual(cpu_seconds("02:03.45"), 123.45)
        self.assertEqual(cpu_seconds("01:02:03"), 3723)
        self.assertEqual(cpu_seconds("2-01:02:03"), 176523)
        with self.assertRaises(ValueError):
            cpu_seconds("bad")

    def test_only_owned_chrome_processes(self):
        text = """10 1 00:01 benchmark.test
11 10 00:02 /Applications/Google Chrome.app/Contents/MacOS/Google Chrome
12 11 00:03 Google Chrome Helper (Renderer)
13 10 00:04 ps
14 1 00:05 chromium
15 12 00:06 chrome_crashpad_handler
"""
        self.assertEqual(chrome_processes(text, 10), {11: 2, 12: 3, 15: 6})

    def test_weighted_usage_multicore_and_process_churn(self):
        usage = CPUUsage()
        usage.observe(0, {})
        usage.observe(1, {11: 10})
        usage.observe(2, {11: 12, 12: 99})  # New child is baselined, not charged 99s.
        usage.observe(4, {11: 13, 12: 100})
        usage.observe(5, {11: 14})  # Exit must not subtract the vanished child's CPU.
        report = usage.report()
        self.assertEqual(report["cpuSeconds"], 5)
        self.assertEqual(report["cpuObservedSeconds"], 4)
        self.assertEqual(report["cpuAveragePercent"], 125)
        self.assertEqual(report["cpuPeakSamplePercent"], 200)

    def test_absent_browser_is_not_zero_usage(self):
        usage = CPUUsage()
        usage.observe(1, {})
        usage.observe(2, {})
        with self.assertRaises(RuntimeError):
            usage.report()

    def test_cpu_summary_is_not_repeated_for_each_size(self):
        rows = summarize([{"variant": "candidate", "case": "timing/full", "rows": [
            {"size": 200, "updateMS": 5}, {"size": 1000, "updateMS": 10}],
            "cpu": {"cpuAveragePercent": 150, "samples": []}}])
        cpu = [row for row in rows if row["phase"] == "whole-case-cpu"]
        self.assertEqual(len(cpu), 1)
        self.assertEqual(cpu[0]["metrics"]["cpuAveragePercent"]["median"], 150)


if __name__ == "__main__":
    unittest.main()
