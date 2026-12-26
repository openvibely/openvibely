"""Exercise the CI selector against real repository diffs, including renames."""

import subprocess
import sys
import tempfile
import unittest
from pathlib import Path

SCRIPT = Path(__file__).with_name("test-scope.py").resolve()


class TestScope(unittest.TestCase):
    def setUp(self):
        temp = tempfile.TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        self.root = Path(temp.name)
        self.git("init", "-q")
        self.write("internal/handler/handler.go")
        self.write("web/templates/pages/old_test.go")
        self.base = self.commit()

    def git(self, *args):
        return subprocess.check_output(["git", *args], cwd=self.root, text=True).strip()

    def write(self, path):
        file = self.root / path
        file.parent.mkdir(parents=True, exist_ok=True)
        file.write_text("package example\n")

    def commit(self):
        self.git("add", ".")
        self.git("-c", "user.name=Test", "-c", "user.email=test@example.org",
                 "commit", "-qm", "fixture")
        return self.git("rev-parse", "HEAD")

    def scope(self, base):
        return subprocess.check_output(
            [sys.executable, SCRIPT, base], cwd=self.root, text=True
        ).strip()

    def test_mixed_test_packages_and_wrong_base(self):
        self.write("internal/handler/a_test.go")
        self.write("internal/handler/b_test.go")
        self.write("web/templates/components/view_test.go")
        self.git("rm", "-q", "web/templates/pages/old_test.go")
        head = self.commit()
        self.assertEqual(self.scope(self.base),
                         "packages=./internal/handler ./web/templates/components ./web/templates/pages")
        self.assertEqual(self.scope(head), "")
        self.assertEqual(self.scope(""), "")

    def test_template_tests_only(self):
        self.write("web/templates/components/picker_test.go")
        self.write("web/templates/pages/extra_test.go")
        self.commit()
        self.assertEqual(self.scope(self.base),
                         "packages=./web/templates/components ./web/templates/pages\n"
                         "templates_only=true")

    def test_production_renamed_to_test(self):
        self.git("mv", "internal/handler/handler.go", "internal/handler/handler_test.go")
        self.commit()
        self.assertEqual(self.scope(self.base), "")

    def test_unrecognized_paths_keep_full_suite(self):
        base = self.base
        for path in ("web/templates/pages/testdata/a_test.go", "internal/testutil/a_test.go",
                     "web/templates/pages/extra\n_test.go", "go.mod", ".github/workflows/test.yml"):
            with self.subTest(path=path):
                self.write(path)
                head = self.commit()
                self.assertEqual(self.scope(base), "")
                base = head


if __name__ == "__main__":
    unittest.main()
