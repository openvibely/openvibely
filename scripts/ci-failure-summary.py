#!/usr/bin/env python3
"""Print the failing Go test output from a GitHub Actions job log read on stdin."""
import re
import sys

TIMESTAMP = re.compile(r"^\ufeff?\d{4}-\d{2}-\d{2}T[\d:.]+Z ?")
NOISE = re.compile(r"ERROR:dbus/")
BUILD_ERROR = re.compile(r"^\S+\.go:\d+:\d+: ")
MAX_RUN_BUFFER = 400
FALLBACK_LINES = 150


def summarize(lines, max_chars):
    out = []
    size = 0
    step = None
    printed_step = None
    run_buf = []
    in_fail = False
    in_panic = False
    pkg_header = None
    tail = []

    def emit(line):
        nonlocal size, printed_step
        if size > max_chars:
            return
        if step is not None and printed_step != step:
            printed_step = step
            line = f"## Step: {step}\n{line}"
        out.append(line)
        size += len(line) + 1
        if size > max_chars:
            out.append("[truncated]")

    for raw in lines:
        line = TIMESTAMP.sub("", raw.rstrip("\n"))
        if NOISE.search(line):
            continue
        tail.append(line)
        if len(tail) > FALLBACK_LINES:
            tail.pop(0)

        if line.startswith("##[group]Run "):
            step = line[len("##[group]Run "):]
            run_buf, in_fail, in_panic = [], False, False
            continue
        if line.startswith("##["):
            continue

        if in_panic:
            emit(line)
            if line == "FAIL" or line.startswith("FAIL\t"):
                in_panic = False
            continue
        if line.startswith("panic:"):
            for buffered in run_buf:
                emit(buffered)
            run_buf = []
            emit(line)
            in_panic = True
            continue
        if line.startswith("--- FAIL"):
            for buffered in run_buf:
                emit(buffered)
            run_buf = []
            emit(line)
            in_fail = True
            continue
        if in_fail and line[:1] in (" ", "\t"):
            emit(line)
            continue
        in_fail = False

        if line.startswith(("=== RUN", "=== CONT", "=== NAME")):
            if "/" in line.split()[-1] and run_buf:
                run_buf.append(line)
            else:
                run_buf = [line]
        elif line.startswith(("--- PASS", "--- SKIP", "PASS", "ok  \t", "=== PAUSE")):
            run_buf = []
        elif line.startswith("# "):
            pkg_header = line
        elif BUILD_ERROR.match(line):
            if pkg_header:
                emit(pkg_header)
                pkg_header = None
            emit(line)
        elif line.startswith("FAIL\t"):
            emit(line)
        elif run_buf:
            run_buf.append(line)
            if len(run_buf) > MAX_RUN_BUFFER:
                run_buf = run_buf[:1] + run_buf[-(MAX_RUN_BUFFER - 1):]

    if not out:
        out = [f"No Go test failure markers found; last {len(tail)} log lines:"] + tail
    return "\n".join(out) + "\n"


if __name__ == "__main__":
    limit = int(sys.argv[1]) if len(sys.argv) > 1 else 100_000
    stdin = open(sys.stdin.fileno(), encoding="utf-8", errors="replace")
    sys.stdout.write(summarize(stdin, limit))
