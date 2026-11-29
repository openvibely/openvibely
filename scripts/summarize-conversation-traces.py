#!/usr/bin/env python3
"""Summarize the opt-in ConversationLoadingMeasurements Chrome captures.

Usage: python3 scripts/summarize-conversation-traces.py BEFORE_DIR AFTER_DIR OUTPUT.csv
Main-thread parse/evaluate is the union of EvaluateScript and v8.compile intervals
before firstPaint (compile is nested inside EvaluateScript, so do not sum both).
Background parser wall times include network waits and are intentionally excluded.
"""
import csv
import json
from pathlib import Path
import statistics
import sys


def sample(directory, page, index):
    stem = Path(directory) / f"{page}-{index:02d}"
    timing = json.loads(stem.with_suffix(".json").read_text())
    events = json.loads(stem.with_suffix(".trace.json").read_text())["traceEvents"]
    paint = next(e for e in events if e["name"] == "firstPaint")
    navigation_id = paint["args"]["data"]["navigationId"]
    start = next(e["ts"] for e in events if e["name"] == "navigationStart"
                 and e.get("args", {}).get("data", {}).get("navigationId") == navigation_id)
    intervals = sorted((max(start, e["ts"]), min(paint["ts"], e["ts"] + e["dur"]))
                       for e in events if e["name"] in ("EvaluateScript", "v8.compile")
                       and e.get("dur", 0) and e["pid"] == paint["pid"]
                       and e["tid"] == paint["tid"] and start <= e["ts"] < paint["ts"])
    elapsed, end = 0, start
    for left, right in intervals:
        elapsed += max(0, right - max(left, end))
        end = max(end, right)
    renderer_events = [e for e in events if e["name"] in ("EvaluateScript", "v8.compile")
                       and "conversation-renderer.js" in e.get("args", {}).get("data", {}).get("url", "")]
    return {
        "page": page, "load": index + 1,
        "document_decoded_bytes": timing["navigation"]["decodedBodySize"],
        "prepaint_parse_evaluate_ms": elapsed / 1000,
        "fcp_ms": next(p["startTime"] for p in timing["paint"] if p["name"] == "first-contentful-paint"),
        "dcl_ms": timing["navigation"]["domContentLoadedEventStart"],
        "renderer_defined": timing["renderer"],
        "renderer_asset_events": len(renderer_events),
        "markdown_asset_requests": sum(any(asset in url for asset in (
            "/conversation-renderer.js", "/marked.min.js", "/highlight.min.js",
            "/highlight-github-dark.min.css", "/file-math-parser.js", "/code-copy.js"
        )) for url in timing["resources"]),
    }


def main():
    rows = []
    for phase, directory in zip(("before", "after"), sys.argv[1:3]):
        for page in ("schedule", "models"):
            samples = [{"phase": phase, **sample(directory, page, i)} for i in range(30)]
            rows.extend(samples)
            if phase == "after":
                assert all(s["renderer_defined"] == "undefined" and not s["renderer_asset_events"]
                           and not s["markdown_asset_requests"] for s in samples)
            print(phase, page, {key: round(statistics.median(s[key] for s in samples), 3)
                               for key in ("document_decoded_bytes", "prepaint_parse_evaluate_ms", "fcp_ms", "dcl_ms")})
    with open(sys.argv[3], "w", newline="") as output:
        writer = csv.DictWriter(output, fieldnames=rows[0].keys())
        writer.writeheader()
        writer.writerows(rows)


if __name__ == "__main__":
    main()
