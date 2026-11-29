import unittest

from profile_report import allocation_hotspots, cpu_hotspots, heap_groups, heap_growth, trace_work, string_retainers


class ProfileReportTests(unittest.TestCase):
    def test_cpu_weights_samples_and_excludes_idle_from_hotspots(self):
        report = cpu_hotspots({"nodes": [
            {"id": 1, "callFrame": {"functionName": "(idle)"}},
            {"id": 2, "callFrame": {"functionName": "parse", "lineNumber": 5}},
        ], "samples": [1, 2, 2], "timeDeltas": [9000, 1000, 2000]})
        self.assertEqual(report["sampledIdleMS"], 9)
        self.assertEqual(report["sampledNonIdleMS"], 3)
        self.assertEqual(report["topSelf"][0]["line"], 6)

    def test_allocations_keep_call_stacks_and_do_not_double_count_parents(self):
        report = allocation_hotspots({"head": {"callFrame": {"functionName": "root"},
            "selfSize": 10, "children": [{"callFrame": {"functionName": "parse"},
                                         "selfSize": 30, "children": []}]}})
        self.assertEqual(report["sampledBytes"], 40)
        self.assertEqual(report["topSites"][0]["sampledBytes"], 30)
        self.assertEqual([f["function"] for f in report["topSites"][0]["stack"]], ["root", "parse"])

    def test_trace_nested_gc_is_not_counted_twice(self):
        report = trace_work({"traceEvents": [
            {"ph": "M", "name": "thread_name", "pid": 1, "tid": 2,
             "args": {"name": "CrRendererMain"}},
            {"ph": "X", "name": "MajorGC", "pid": 1, "tid": 2, "ts": 0, "dur": 1000},
            {"ph": "X", "name": "V8.GC_MARK", "pid": 1, "tid": 2, "ts": 100, "dur": 500},
            {"ph": "X", "name": "Layout", "pid": 1, "tid": 2, "ts": 1000, "dur": 2000},
        ]})
        self.assertEqual(report, {"renderer-main:gcMS": 1, "renderer-main:layoutMS": 2})

    def test_string_retainer_paths_skip_weak_shortcuts(self):
        snapshot = {"snapshot": {"meta": {
            "node_fields": ["type", "name", "self_size", "edge_count"],
            "node_types": [["synthetic", "object", "string"], "string", "number", "number"],
            "edge_fields": ["type", "name_or_index", "to_node"],
            "edge_types": [["property", "weak", "internal"], "string_or_number", "node"]}},
            "strings": ["root", "model", "source", "rows", "resultOutput", "weak shortcut"],
            "nodes": [0, 0, 0, 2, 1, 1, 16, 1, 2, 2, 4096, 0],
            "edges": [1, 5, 8, 0, 3, 4, 0, 4, 8]}
        rows = string_retainers(snapshot)
        self.assertEqual(rows[0]["shallowBytes"], 4096)
        self.assertEqual([step["edge"] for step in rows[0]["rootPath"]], ["rows", "resultOutput"])

    def test_snapshot_fields_are_read_from_schema_and_strings_aggregated(self):
        fixture = {"snapshot": {"meta": {"node_fields": ["type", "name", "self_size"],
            "node_types": [["string", "object"], "string", "number"]}},
            "strings": ["private contents", "other contents", "Array"],
            "nodes": [0, 0, 20, 0, 1, 40, 1, 2, 80]}
        groups = heap_groups(fixture)
        self.assertEqual(groups[("string", "")], {"count": 2, "shallowBytes": 60})
        rows = heap_growth({}, groups)
        self.assertEqual(rows[0]["name"], "Array")
        self.assertEqual(rows[0]["shallowBytesDelta"], 80)


if __name__ == "__main__":
    unittest.main()
