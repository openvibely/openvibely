"""Identify test-only PRs from the checked-out merge, never from PR input paths."""

import re
import subprocess
import sys

# Only direct Go test files in these packages qualify. Shared helpers, assets,
# modules, testdata and workflow changes all require the complete suite.
TEST_FILE = re.compile(
    rb"(web/templates/(?:pages|components)|internal/(?:handler|service|persistence/sqlite(?:/database)?))"
    rb"/[A-Za-z0-9_]+_test[.]go"
)


def test_packages(base):
    if not re.fullmatch(r"[0-9a-f]{40}", base):
        return []
    try:
        parent = subprocess.check_output(["git", "rev-parse", "--verify", "HEAD^1"])
        if parent.decode().strip() != base:
            return []
        # Include both paths of a rename, even when one side is outside the list.
        diff = subprocess.check_output(
            ["git", "diff", "--name-only", "--no-renames", "-z", base, "HEAD", "--"]
        )
    except subprocess.CalledProcessError:
        return []

    packages = set()
    for path in diff.rstrip(b"\0").split(b"\0"):
        match = TEST_FILE.fullmatch(path)
        if not match:
            return []
        packages.add("./" + match[1].decode())
    return sorted(packages)


if __name__ == "__main__":
    packages = test_packages(sys.argv[1])
    if packages:
        print("packages=" + " ".join(packages))
        if all(package.startswith("./web/templates/") for package in packages):
            print("templates_only=true")
