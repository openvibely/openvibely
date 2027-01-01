"""Combine the Go profiles produced by the three levels with handler tests."""
import argparse
from pathlib import Path
import re
import sys


CI_LEVELS = ("components", "e2e")
HANDLER_LEVELS = (*CI_LEVELS, "performance")
BLOCK = re.compile(r"(.+:\d+\.\d+,\d+\.\d+) (\d+) (\d+)")


def merge(directory, output, levels=HANDLER_LEVELS):
    mode = None
    blocks = {}
    for level in levels:
        path = directory / f"coverage.handler-ui.{level}.out"
        with path.open() as profile:
            header = profile.readline().strip()
            if header not in ("mode: set", "mode: count", "mode: atomic") or mode not in (None, header):
                raise ValueError(f"{path}: incompatible coverage header {header!r}, previous {mode!r}")
            mode = header
            rows = 0
            for rows, line in enumerate(profile, 1):
                match = BLOCK.fullmatch(line.rstrip("\n"))
                if not match:
                    raise ValueError(f"{path}:{rows + 1}: invalid coverage record")
                span, statements, hits = match.groups()
                previous, total = blocks.get(span, (statements, 0))
                if previous != statements:
                    raise ValueError(f"{path}: different statement counts for {span}")
                # Go set profiles record presence. Count and atomic record executions.
                total += int(hits)
                blocks[span] = (statements, int(total > 0) if mode == "mode: set" else total)
            if not rows:
                raise ValueError(f"{path}: no coverage records")

    print(mode, file=output)
    for span, (statements, hits) in blocks.items():
        print(span, statements, hits, file=output)


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("directory", type=Path)
    parser.add_argument("--ci", action="store_true", help="Merge only component and E2E profiles")
    args = parser.parse_args()
    merge(args.directory, sys.stdout, CI_LEVELS if args.ci else HANDLER_LEVELS)
