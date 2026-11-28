#!/usr/bin/env python3
"""Measure Go filesystem API calls separately from uninstrumented timing.

Usage: python3 scripts/benchmark-knowledge-fsops.py [repository]
Uses a temporary Go overlay; never modifies the Go installation. Counts calls to
os.Stat, os.Lstat, os.OpenFile and (*os.File).ReadDir, including watcher activity.
These are metadata/open/directory-list API operations, not kernel syscall totals;
reads, closes, SQLite's direct I/O and direct fsnotify syscalls are not counted.
"""
import json
import os
import shutil
import pathlib
import subprocess
import sys
import tempfile

repo = pathlib.Path(sys.argv[1] if len(sys.argv) > 1 else ".").resolve()
goroot = pathlib.Path(subprocess.check_output(["go", "env", "GOROOT"], cwd=repo, text=True).strip())
with tempfile.TemporaryDirectory(prefix="knowledge-fsops-") as directory:
    temp = pathlib.Path(directory)
    # Downloaded Go toolchains live inside GOMODCACHE, where Go disallows
    # overlays. Copy sources outside that cache, retaining the installed tools.
    local_root = temp / "goroot"
    local_root.mkdir()
    for child in goroot.iterdir():
        if child.name == "src":
            shutil.copytree(child, local_root / child.name)
        else:
            (local_root / child.name).symlink_to(child, target_is_directory=child.is_dir())
    goroot = local_root
    env = dict(os.environ, GOROOT=str(goroot), GOTOOLCHAIN="local")
    replacements = {}
    signatures = {
        "stat.go": ["func Stat(name string) (FileInfo, error) {", "func Lstat(name string) (FileInfo, error) {"],
        "file.go": ["func OpenFile(name string, flag int, perm FileMode) (*File, error) {"],
        "dir.go": ["func (f *File) ReadDir(n int) ([]DirEntry, error) {"],
    }
    for name, needles in signatures.items():
        source = goroot / "src/os" / name
        content = source.read_text()
        for needle in needles:
            assert content.count(needle) == 1, needle
            content = content.replace(needle, needle + "\nknowledgeFSOps.Add(1)")
        target = temp / name
        target.write_text(content)
        replacements[str(source)] = str(target)
    helper = temp / "knowledge_fsops.go"
    helper.write_text('''package os
import "sync/atomic"
var knowledgeFSOps atomic.Uint64
var knowledgeActive atomic.Int64
var knowledgePeak atomic.Int64
func KnowledgeFSOps() uint64 { return knowledgeFSOps.Load() }
func KnowledgePeakBuilders() int64 { return knowledgePeak.Load() }
func KnowledgeResetPeak() { knowledgePeak.Store(0) }
func KnowledgeBeginBuilder() func() {
 n := knowledgeActive.Add(1)
 for old := knowledgePeak.Load(); n > old; old = knowledgePeak.Load() {
  if knowledgePeak.CompareAndSwap(old,n) { break }
 }
 return func() { knowledgeActive.Add(-1) }
}
''')
    replacements[str(goroot / "src/os/knowledge_fsops.go")] = str(helper)
    source = repo / "pkg/knowledgecache/cache.go"
    content = source.read_text()
    needle = "value := build()" if "value := build()" in content else "value = build()"
    assert content.count(needle) == 1
    content = content.replace(needle, "stopKnowledgeBuild := os.KnowledgeBeginBuilder()\n" + needle + "\nstopKnowledgeBuild()")
    target = temp / "cache.go"
    target.write_text(content)
    replacements[str(source)] = str(target)
    source = repo / "internal/service/managed_knowledge_benchmark_test.go"
    content = source.read_text()
    content = content.replace("var warm time.Duration", "os.KnowledgeResetPeak()\nvar warm time.Duration\nvar fsops uint64")
    content = content.replace("b.StartTimer()", "fsStart := os.KnowledgeFSOps()\nb.StartTimer()")
    content = content.replace("wg.Wait()", "wg.Wait()\nfsops += os.KnowledgeFSOps() - fsStart")
    pos = content.rindex("b.StopTimer()") + len("b.StopTimer()")
    content = content[:pos] + '\nb.ReportMetric(float64(fsops)/float64(b.N), "fsops/op")\nb.ReportMetric(float64(os.KnowledgePeakBuilders()), "peak-builders")' + content[pos:]
    target = temp / source.name
    target.write_text(content)
    replacements[str(source)] = str(target)
    overlay = temp / "overlay.json"
    overlay.write_text(json.dumps({"Replace": replacements}))
    subprocess.run([str(goroot / "bin/go"), "test", "-overlay", str(overlay), "./internal/service", "-run", "^$", "-bench", "BenchmarkKnowledgeConsumers", "-benchtime=1x", "-benchmem"], cwd=repo, env=env, check=True)
