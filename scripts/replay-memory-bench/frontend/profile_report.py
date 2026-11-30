"""Attribute diagnostic profiles; timings are sampled/self time, not CPU percent."""
from collections import defaultdict, deque
import json
import hashlib
from pathlib import Path


def frame_label(frame):
    return {"function": frame.get("functionName") or "(anonymous)",
            "url": frame.get("url", ""), "scriptId": frame.get("scriptId", ""),
            "line": frame.get("lineNumber", -1) + 1,
            "column": frame.get("columnNumber", -1) + 1}


def cpu_hotspots(profile):
    nodes = {node["id"]: node for node in profile["nodes"]}
    weights = defaultdict(float)
    for node, delta in zip(profile.get("samples", []), profile.get("timeDeltas", [])):
        weights[node] += delta / 1000
    rows = [{**frame_label(nodes[node]["callFrame"]), "selfMS": value}
            for node, value in weights.items()]
    idle = sum(row["selfMS"] for row in rows if row["function"] == "(idle)")
    busy = [row for row in rows if row["function"] not in ("(idle)", "(root)")]
    return {"sampledIdleMS": idle, "sampledNonIdleMS": sum(row["selfMS"] for row in busy),
            "topSelf": sorted(busy, key=lambda row: -row["selfMS"])[:30]}


def allocation_hotspots(profile):
    rows = []
    def visit(node, stack):
        frame = frame_label(node["callFrame"])
        stack = stack + [frame]
        if node.get("selfSize", 0):
            rows.append({**frame, "sampledBytes": node["selfSize"], "stack": stack})
        for child in node.get("children", []):
            visit(child, stack)
    visit(profile["head"], [])
    return {"sampledBytes": sum(row["sampledBytes"] for row in rows),
            "topSites": sorted(rows, key=lambda row: -row["sampledBytes"])[:30]}


def heap_groups(snapshot):
    meta = snapshot["snapshot"]["meta"]
    fields = meta["node_fields"]
    indexes = {name: fields.index(name) for name in ("type", "name", "self_size")}
    types = meta["node_types"][indexes["type"]]
    nodes, strings = snapshot["nodes"], snapshot["strings"]
    groups = defaultdict(lambda: {"count": 0, "shallowBytes": 0})
    for offset in range(0, len(nodes), len(fields)):
        kind = types[nodes[offset + indexes["type"]]]
        # Aggregate strings without exposing literal fixture text or fragmenting totals.
        name = "" if "string" in kind else strings[nodes[offset + indexes["name"]]]
        value = groups[(kind, name)]
        value["count"] += 1
        value["shallowBytes"] += nodes[offset + indexes["self_size"]]
    return groups


def heap_growth(before, after):
    rows = []
    for key in before.keys() | after.keys():
        old, new = before.get(key, {}), after.get(key, {})
        delta = new.get("shallowBytes", 0) - old.get("shallowBytes", 0)
        if delta:
            rows.append({"type": key[0], "name": key[1], "shallowBytesDelta": delta,
                         "countDelta": new.get("count", 0) - old.get("count", 0)})
    return sorted(rows, key=lambda row: -row["shallowBytesDelta"])[:30]


def string_retainers(snapshot, limit=5):
    """Shortest non-weak root paths to the largest string nodes, not dominator sizes."""
    meta = snapshot["snapshot"]["meta"]
    fields, edge_fields = meta["node_fields"], meta["edge_fields"]
    nodes, edges, strings = snapshot["nodes"], snapshot["edges"], snapshot["strings"]
    width, edge_width = len(fields), len(edge_fields)
    kind_i, name_i, size_i, count_i = [fields.index(key) for key in ("type", "name", "self_size", "edge_count")]
    edge_kind_i, edge_name_i, target_i = [edge_fields.index(key) for key in ("type", "name_or_index", "to_node")]
    kinds, edge_kinds = meta["node_types"][kind_i], meta["edge_types"][edge_kind_i]
    targets = sorted((offset for offset in range(0, len(nodes), width)
                      if kinds[nodes[offset + kind_i]] == "string"),
                     key=lambda offset: -nodes[offset + size_i])[:limit]
    reverse = defaultdict(list)
    cursor = 0
    for source in range(0, len(nodes), width):
        for _ in range(nodes[source + count_i]):
            kind = edge_kinds[edges[cursor + edge_kind_i]]
            if kind != "weak":
                name = edges[cursor + edge_name_i]
                label = str(name) if kind in ("element", "hidden") else strings[name]
                reverse[edges[cursor + target_i]].append((source, kind, label))
            cursor += edge_width
    results = []
    for target in targets:
        parents = {target: None}
        queue = deque([target])
        while queue and 0 not in parents:
            current = queue.popleft()
            for source, kind, label in reverse[current]:
                if source not in parents:
                    parents[source] = (current, kind, label)
                    queue.append(source)
        path, current = [], 0
        if current in parents:
            while parents[current] is not None:
                child, kind, label = parents[current]
                path.append({"nodeIndex": current // width,
                             "type": kinds[nodes[current + kind_i]],
                             "name": strings[nodes[current + name_i]][:120],
                             "edgeType": kind, "edge": label})
                current = child
        results.append({"nodeIndex": target // width, "shallowBytes": nodes[target + size_i],
                        "preview": strings[nodes[target + name_i]][:80], "rootPath": path})
    return results


def union_duration(intervals):
    end, total = float("-inf"), 0
    for start, stop in sorted(intervals):
        total += max(0, stop - max(start, end))
        end = max(end, stop)
    return total


def trace_work(trace):
    groups = defaultdict(list)
    main_threads = {(e["pid"], e["tid"]) for e in trace.get("traceEvents", [])
                    if e.get("ph") == "M" and e.get("name") == "thread_name"
                    and e.get("args", {}).get("name") == "CrRendererMain"}
    for event in trace.get("traceEvents", []):
        if event.get("ph") != "X" or not event.get("dur"):
            continue
        name = event.get("name", "")
        category = ("layout" if name in ("Layout", "UpdateLayoutTree") else
                    "paint" if name in ("Paint", "PrePaint", "Layerize") else
                    "gc" if name in ("MinorGC", "MajorGC") or name.startswith("V8.GC") else None)
        if category:
            scope = "renderer-main" if (event["pid"], event["tid"]) in main_threads else "other-thread"
            groups[(scope, category, event["pid"], event["tid"])].append((event["ts"], event["ts"] + event["dur"]))
    totals = defaultdict(float)
    for (scope, category, _, _), intervals in groups.items():
        totals[scope + ":" + category + "MS"] += union_duration(intervals) / 1000
    return dict(totals)


def summarize_profile(directory):
    directory = Path(directory)
    load = lambda name: json.loads((directory / name).read_text())
    metadata = load("metadata.json")
    after_snapshot = load("after.heapsnapshot")
    report = {"analysisSha256": hashlib.sha256(Path(__file__).read_bytes()).hexdigest(), "scope": metadata["scope"], "cpu": cpu_hotspots(load("cpu.cpuprofile")),
              "allocations": allocation_hotspots(load("allocations.heapprofile")),
              "trace": trace_work(load("trace.json")),
              "memory": {"before": metadata["before"], "after": metadata["after"],
                         "topShallowGrowth": heap_growth(heap_groups(load("before.heapsnapshot")),
                                                         heap_groups(after_snapshot)),
                         "largestStringRetainers": string_retainers(after_snapshot)}}
    scripts = {script["scriptId"]: script for script in metadata.get("scripts", [])}
    for row in report["cpu"]["topSelf"] + report["allocations"]["topSites"]:
        for frame in [row, *row.get("stack", [])]:
            script = scripts.get(frame["scriptId"])
            source = "sources/" + frame["scriptId"] + ".js"
            if script and (directory / source).is_file():
                frame["savedSource"] = source
                frame["savedSourceLine"] = frame["line"] - script.get("startLine", 0)
    (directory / "hotspots.json").write_text(json.dumps(report, indent=2) + "\n")
    lines = ["# Streaming profile hotspots", "", report["scope"], "",
             "Sampled main-thread self time excludes idle below. Function names may repeat at different call sites.", "",
             "| Function | Source | Self ms |", "|---|---|---:|"]
    def markdown(value):
        return str(value).replace("|", "\\|").replace("\n", " ")
    def location(row):
        if "savedSource" in row:
            return f"{row['savedSource']}:{row['savedSourceLine']}"
        return f"{row['url']}:{row['line']}:{row['column']}"
    for row in report["cpu"]["topSelf"][:15]:
        lines.append(f"| {markdown(row['function'])} | {markdown(location(row))} | {row['selfMS']:.2f} |")
    lines += ["", "## Allocation sites", "", "Sampled allocation estimates include objects collected during the workload; these are not retained bytes.", "",
              "| Function | Source | Estimated allocated MiB |", "|---|---|---:|"]
    for row in report["allocations"]["topSites"][:15]:
        lines.append(f"| {markdown(row['function'])} | {markdown(location(row))} | {row['sampledBytes']/1048576:.2f} |")
    lines += ["", "## Largest retained strings", "",
              "Shortest non-weak root paths; these are not dominator retained sizes.", ""]
    for row in report["memory"]["largestStringRetainers"]:
        path = " → ".join(step["edge"] for step in row["rootPath"])
        lines.append(f"- Node {row['nodeIndex']}, {row['shallowBytes']/1024:.1f} KiB: {path}")
    lines += ["", "Full allocation stacks, trace categories and post-GC shallow-size growth: hotspots.json.",
              "Open trace.json in Chrome Performance and the .heapsnapshot files in Memory for retaining paths.",
              "Shallow-size growth is not dominator retained size and does not establish a leak.", ""]
    (directory / "hotspots.md").write_text("\n".join(lines))
    return report
