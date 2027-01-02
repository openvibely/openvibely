"""Run with python3 scripts/test_ui_tooling.py. No browser is launched."""
import io
import os
from pathlib import Path
import re
import subprocess
import tempfile
import unittest

from merge_ui_coverage import HANDLER_LEVELS, merge


ROOT = Path(__file__).resolve().parents[1]


class HandlerCoverageTests(unittest.TestCase):
    def setUp(self):
        temp = tempfile.TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        self.directory = Path(temp.name)
        self.paths = [self.directory / f"coverage.handler-ui.{level}.out" for level in HANDLER_LEVELS]

    def test_ci_requires_only_components_and_e2e(self):
        command = ["python3", "scripts/merge_ui_coverage.py", str(self.directory), "--ci"]
        for path in self.paths[:2]:
            path.write_text("mode: set\nx.go:1.1,1.2 1 1\n")
        self.assertEqual(subprocess.check_output(command, cwd=ROOT, text=True),
                         "mode: set\nx.go:1.1,1.2 1 1\n")
        self.paths[1].unlink()
        self.assertNotEqual(subprocess.run(command, cwd=ROOT, capture_output=True).returncode, 0)

    def test_union_set_and_sum_counters_once_per_span(self):
        for mode, expected in (("set", 1), ("count", 5), ("atomic", 5)):
            with self.subTest(mode=mode):
                header = f"mode: {mode}\n"
                first = "path with spaces.go:1.2,3.4 2 "
                second = "other.go:5.6,7.8 1 0\n"
                hits = 1 if mode == "set" else 4
                self.paths[0].write_text(header + first + "1\n")
                self.paths[1].write_text(header + second + first + f"{hits}\n")
                self.paths[2].write_text(header + first + "0\n")
                output = io.StringIO()
                merge(self.directory, output)
                self.assertEqual(output.getvalue(), header + first + f"{expected}\n" + second)

    def test_reject_partial_or_incompatible_profiles_before_output(self):
        record = "x.go:1.1,1.2 1 1\n"
        for path in self.paths[:-1]:
            path.write_text("mode: set\n" + record)
        with self.assertRaises(FileNotFoundError):
            merge(self.directory, io.StringIO())
        for bad in ("mode: set\n", "mode: count\n" + record, "mode: set\nbroken\n",
                    "mode: set\nx.go:1.1,1.2 2 1\n"):
            self.paths[-1].write_text(bad)
            output = io.StringIO()
            with self.assertRaises(ValueError):
                merge(self.directory, output)
            self.assertEqual(output.getvalue(), "")


class SelectorTests(unittest.TestCase):
    def test_levels_partition_browser_declarations(self):
        # Capture actual go test arguments, including selectors on other platforms.
        with tempfile.TemporaryDirectory() as temp:
            for tool in ("go", "node"):
                stub = Path(temp) / tool
                stub.write_text(f'#!/bin/sh\necho "{tool} $*"\n')
                stub.chmod(0o755)
            env = dict(os.environ, PATH=temp + os.pathsep + os.environ["PATH"], UI_COVERAGE_DIR=".")

            def commands(level):
                target = "test-ui" if level == "all" else "test-ui-" + level
                result = subprocess.check_output(["make", target], cwd=ROOT, env=env, text=True)
                node_calls = [line for line in result.splitlines() if line.startswith("node ")]
                expected = ["node --test web/tests/page_lifecycle.test.cjs"] if level in ("logic", "all") else []
                self.assertEqual(node_calls, expected, level)
                return [line.split() for line in result.splitlines() if line.startswith("go test ")]

            focused = []
            owners = {}
            handler_levels = []
            for level in ("logic", "components", "e2e", "performance"):
                calls = commands(level)
                focused.extend(calls)
                for args in calls:
                    package = args[2]
                    if package == "./internal/handler":
                        self.assertIn("-coverpkg=./...", args)
                        self.assertIn(f"-coverprofile=./coverage.handler-ui.{level}.out", args)
                        handler_levels.append(level)
                    owners.setdefault(package, []).append((level, re.compile(args[args.index("-run") + 1])))
            self.assertEqual(handler_levels, list(HANDLER_LEVELS))
            self.assertEqual(commands("all"), focused)
            for package in ("./internal/handler", "./web/templates/components", "./web/templates/pages"):
                for path in (ROOT / package).glob("*_test.go"):
                    names = re.findall(r"^func (TestBrowser(Logic|Component|Functional|Performance)_\w+)\(",
                                       path.read_text(), re.MULTILINE)
                    for name, prefix in names:
                        expected = {"Logic": "logic", "Component": "components", "Performance": "performance",
                                    "Functional": "e2e"}
                        matches = [level for level, pattern in owners[package] if pattern.match(name)]
                        self.assertEqual(matches, [expected[prefix]], f"{package}/{name}")


if __name__ == "__main__":
    unittest.main()
