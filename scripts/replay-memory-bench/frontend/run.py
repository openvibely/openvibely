#!/usr/bin/env python3
"""Manual renderer benchmarks in isolated archives of two committed revisions."""
import argparse
import hashlib
import json
import os
from pathlib import Path
import platform
import shutil
import statistics
import subprocess
import tempfile

from cpu_usage import run_sampled
from profile_report import summarize_profile

HERE = Path(__file__).resolve().parent
MARKDOWN_SCENARIOS = ["headings", "lists", "tables", "blockquotes", "rules", "code-blocks", "markdown-mixed"]
STREAMING_SCENARIOS = ["text-only", "tools-only", "mixed", *MARKDOWN_SCENARIOS]
SUITES = {"timing": "Timing", "memory": "Memory", "preview": "Preview", "streaming": "Streaming"}


def command(args, **kwargs):
    return subprocess.run(args, check=True, text=True, **kwargs)


def summarize(samples):
    groups = {}
    for sample in samples:
        baseline = next((r for r in sample["rows"] if r.get("label") == "empty"), {})
        rows = list(sample["rows"])
        if "cpu" in sample:
            rows.append(dict(size=0, label="whole-case-cpu",
                             **{key: value for key, value in sample["cpu"].items() if key != "samples"}))
        for row in rows:
            key = (sample["variant"], sample["case"], row.get("scenario", ""),
                   row.get("label", "update"), row["size"])
            group = groups.setdefault(key, {})
            for field, value in row.items():
                if field == "updates" and value:
                    group.setdefault("updateMS", []).append(statistics.median(value))
                elif isinstance(value, (int, float)) and field != "size":
                    if field in ("heap", "rss", "peakRSS", "peakHeap", "beforeGC"):
                        base_field = {"peakRSS": "rss", "peakHeap": "heap", "beforeGC": "heap"}.get(field, field)
                        value = (value - baseline.get(base_field, 0)) / 1048576
                        field += "MiBAboveEmpty"
                    group.setdefault(field, []).append(value)
    return [dict(zip(("variant", "case", "scenario", "phase", "size"), key),
                 metrics={field: {"median": statistics.median(values), "min": min(values),
                                  "max": max(values), "samples": len(values)}
                          for field, values in metrics.items()})
            for key, metrics in sorted(groups.items())]


def benchmark_cases(suite, mode, scenario="all", size_kib=None):
    cases = []
    for selected in (SUITES if suite == "all" else [suite]):
        for display in (["compact", "full"] if mode == "both" else [mode]):
            if selected == "streaming":
                scenarios = STREAMING_SCENARIOS if scenario == "all" else MARKDOWN_SCENARIOS if scenario == "markdown-all" else [scenario]
                sizes = [size_kib] if size_kib else [64, 256, 1024]
            else:
                scenarios = ["tools", "unmatched", "thinking", "unfinished"] if selected == "memory" else [None]
                sizes = [None]
            for content in scenarios:
                for size in sizes:
                    parts = ["TestFrontendBenchmark" + SUITES[selected], display, content, size]
                    cases.append("/".join(str(part) for part in parts if part is not None))
    return cases


def benchmark_pattern(case):
    # Retain historical case IDs in samples and profiles. Only the injected Go
    # test names need the performance prefix for browser discovery and rendering.
    test = case.replace("TestFrontendBenchmark", "TestBrowserPerformance_FrontendBenchmark", 1)
    return "/".join("^" + part + "$" for part in test.split("/"))


def install_browser_helper(suite, destination, source):
    """Use identical dedicated Chrome and profiling hooks in both archives."""
    if suite not in ("streaming", "all"):
        return
    original, current = destination.read_text(), source.read_text()
    begin = "func runIncrementalChatBrowser("
    # The adjacent test changed levels. Keep its revision-specific name and body.
    def first_test(text):
        for prefix in ("Component", "Functional"):
            marker = f"func TestBrowser{prefix}_IncrementalChatRendering("
            if marker in text:
                return text.index(marker)
        raise ValueError("missing incremental rendering test after browser helper")

    helper = current[current.index(begin):first_test(current)]
    # Even unreachable calls to the shared UI harness break older Go builds.
    # Require explicit boundaries so a refactor cannot silently drop profiling.
    start = "\t// BEGIN shared incremental browser\n"
    stop = "\t// END shared incremental browser\n"
    if helper.count(start) != 1 or helper.count(stop) != 1 or helper.index(stop) < helper.index(start):
        raise ValueError("expected one shared incremental browser block in " + str(source))
    dedicated = helper[:helper.index(start)] + helper[helper.index(stop) + len(stop):]
    destination.write_text(original[:original.index(begin)] + dedicated + original[first_test(original):])


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--baseline", default="main")
    parser.add_argument("--candidate", default="HEAD")
    parser.add_argument("--suite", choices=[*SUITES, "all"], default="timing")
    parser.add_argument("--mode", choices=["compact", "full", "both"], default="both")
    parser.add_argument("--runs", type=int, default=5)
    parser.add_argument("--output", required=True)
    parser.add_argument("--cpu", action="store_true", help="Sample Chrome process CPU usage in separate diagnostic runs")
    parser.add_argument("--scenario", choices=["all", "markdown-all", *STREAMING_SCENARIOS], default="all", help="Streaming content type")
    parser.add_argument("--size-kib", type=int, choices=[64, 256, 1024], help="Streaming source size")
    parser.add_argument("--profile", action="store_true", help="Streaming-only CPU trace, allocation profiles and heap snapshots (Node 22+)")
    args = parser.parse_args()
    if args.profile and (args.suite != "streaming" or args.cpu):
        parser.error("--profile requires --suite streaming and must run separately from --cpu measurements")
    if args.profile:
        if not shutil.which("node"):
            parser.error("--profile requires Node 22+")
        version = command(["node", "--version"], capture_output=True).stdout.strip()
        if int(version.lstrip("v").split(".")[0]) < 22:
            parser.error("--profile requires Node 22+")
    if (args.scenario != "all" or args.size_kib) and args.suite != "streaming":
        parser.error("--scenario and --size-kib require --suite streaming")
    if args.runs < 1:
        parser.error("--runs must be positive")
    if platform.system() not in ("Darwin", "Linux"):
        parser.error("process RSS sampling requires macOS or Linux ps")
    repo = Path(command(["git", "-C", str(HERE), "rev-parse", "--show-toplevel"], capture_output=True).stdout.strip())
    output = Path(args.output).resolve()
    if output.is_relative_to(repo):
        parser.error("output must be outside the repository")
    revisions = {name: command(["git", "-C", str(repo), "rev-parse", "--verify", ref + "^{commit}"], capture_output=True).stdout.strip()
                 for name, ref in (("baseline", args.baseline), ("candidate", args.candidate))}
    output.mkdir(parents=True, exist_ok=False)
    sources = sorted(HERE.glob("*.go.txt"))
    streaming_fixture = repo / "web/templates/components/chat_streaming_benchmark_test.go"
    browser_helper = repo / "web/templates/components/chat_incremental_browser_test.go"
    chrome = next((p for p in ["/Applications/Google Chrome.app/Contents/MacOS/Google Chrome",
                              shutil.which("google-chrome"), shutil.which("chromium"), shutil.which("chromium-browser")]
                   if p and Path(p).is_file()), None)
    if not chrome:
        raise SystemExit("Chrome/Chromium is required")
    manifest = {"revisions": revisions, "arguments": vars(args), "platform": platform.platform(),
                "go": command(["go", "version"], capture_output=True).stdout.strip(),
                "chrome": command([chrome, "--version"], capture_output=True).stdout.strip(),
                "harness_sha256": {p.name: hashlib.sha256(p.read_bytes()).hexdigest() for p in [Path(__file__), HERE / "cpu_usage.py", HERE / "profile_stream.mjs", HERE / "profile_report.py", browser_helper, streaming_fixture, *sources]}}
    if args.profile:
        manifest["node"] = version
    (output / "manifest.json").write_text(json.dumps(manifest, indent=2) + "\n")
    cases = benchmark_cases(args.suite, args.mode, args.scenario, args.size_kib)
    samples = []
    with tempfile.TemporaryDirectory(prefix="ov-frontend-bench-") as temporary:
        roots = {}
        for variant, sha in revisions.items():
            root = Path(temporary) / variant
            root.mkdir()
            archive = Path(temporary) / (variant + ".tar")
            command(["git", "-C", str(repo), "archive", "--format=tar", "--output=" + str(archive), sha])
            command(["tar", "-xf", str(archive), "-C", str(root)])
            for source in sources:
                (root / "web/templates/components" / ("frontend_bench_" + source.name.removesuffix(".txt"))).write_bytes(source.read_bytes())
            (root / "web/templates/components" / streaming_fixture.name).write_bytes(streaming_fixture.read_bytes())
            install_browser_helper(args.suite, root / "web/templates/components" / browser_helper.name, browser_helper)
            with (output / (variant + "-build.log")).open("w") as log:
                command(["go", "test", "-c", "-o", str(root / "benchmark.test"), "./web/templates/components"], cwd=root, stdout=log, stderr=subprocess.STDOUT)
            roots[variant] = root
        for run in range(1, args.runs + 1):
            # Alternate execution order; never run browsers or builds concurrently.
            for variant in (["baseline", "candidate"] if run % 2 else ["candidate", "baseline"]):
                root = roots[variant]
                for case in cases:
                    name = f"{variant}-{run}-{case.replace('/', '-')}"
                    print(name, flush=True)
                    pattern = benchmark_pattern(case)
                    env = dict(os.environ, OPENVIBELY_SKIP_BROWSER_TESTS="0")
                    if args.profile:
                        env.update(OV_FRONTEND_PROFILE_DIR=str(output / (name + ".profile")),
                                   OV_FRONTEND_PROFILE_SCRIPT=str(HERE / "profile_stream.mjs"))
                    cpu = None
                    with (output / (name + ".log")).open("w") as log:
                        execute = run_sampled if args.cpu else subprocess.run
                        extra = {"cpu_output": output / (name + ".cpu.json")} if args.cpu else {}
                        result = execute([str(root / "benchmark.test"), "-test.v", "-test.run=" + pattern,
                                                 "-test.timeout=4m"], cwd=root / "web/templates/components",
                                                env=env, stdout=log, stderr=subprocess.STDOUT, timeout=250, **extra)
                        if args.cpu:
                            result, cpu = result
                    text = (output / (name + ".log")).read_text()
                    reports = [json.loads(line.split("FRONTEND_RESULT ", 1)[1])
                               for line in text.splitlines() if "FRONTEND_RESULT " in line]
                    if result.returncode or "--- SKIP:" in text or len(reports) != 1 or not reports[0]:
                        raise RuntimeError(f"Failed or missing benchmark: {name}; see saved log")
                    expected_sizes = {int(case.split("/")[-1])} if case.startswith("TestFrontendBenchmarkStreaming/") else {200, 1000, 5000}
                    if expected_sizes - {row.get("size") for row in reports[0]}:
                        raise RuntimeError(f"Incomplete sizes: {name}")
                    samples.append({"variant": variant, "run": run, "case": case, "rows": reports[0]})
                    if cpu is not None:
                        samples[-1]["cpu"] = cpu
                    if args.profile:
                        directory = output / (name + ".profile")
                        summarize_profile(directory)
                        samples[-1]["profile"] = directory.name
                    (output / ("profiled-samples.json" if args.profile else "samples.json")).write_text(json.dumps(samples, indent=2) + "\n")
    summary = summarize(samples)
    summary_prefix = "profiled-summary" if args.profile else "summary"
    (output / (summary_prefix + ".json")).write_text(json.dumps(summary, indent=2) + "\n")
    lines = ["# Frontend benchmark results" + (" — PROFILED DIAGNOSTICS, NOT TIMING COMPARISONS" if args.profile else ""), "", "Pinned revisions and environment: manifest.json. Raw samples: " + ("profiled-samples.json." if args.profile else "samples.json."),
             "Memory columns are MiB above the empty-page baseline. RSS sums processes and may double-count shared pages.",
             "CPU rows cover whole browser cases (Size=0), including setup, waits and cleanup; 100% is one core. Peak is a sampled interval, not instantaneous.",
             "Streaming sizes are KiB; other sizes are call/section counts. Streaming uses sustained 1 KiB arrivals every 50 ms. Other suites measure individual updates. These are not page-load timings.", "",
             "| Revision | Case | Scenario | Phase | Size | Metric | Median | Min | Max | Runs |",
             "|---|---|---|---|---:|---|---:|---:|---:|---:|"]
    for row in summary:
        for metric, value in row["metrics"].items():
            lines.append(f"| {row['variant']} | {row['case']} | {row['scenario']} | {row['phase']} | {row['size']} | {metric} | {value['median']:.3f} | {value['min']:.3f} | {value['max']:.3f} | {value['samples']} |")
    (output / (summary_prefix + ".md")).write_text("\n".join(lines) + "\n")
    print(f"Results: {output / (summary_prefix + '.md')}")


if __name__ == "__main__":
    main()
