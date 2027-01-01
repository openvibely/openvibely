"""Combine the Go profiles produced by the three levels with handler tests."""
from pathlib import Path
import re
import sys


HANDLER_LEVELS = ("components", "e2e", "performance")
BLOCK = re.compile(r"(.+:\d+\.\d+,\d+\.\d+) (\d+) (\d+)")


def merge(directory, output):
    mode = None
    blocks = {}
    for level in HANDLER_LEVELS:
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
    merge(Path(sys.argv[1]), sys.stdout)
