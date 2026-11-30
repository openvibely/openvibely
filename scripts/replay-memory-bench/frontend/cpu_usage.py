"""Sample cumulative CPU time for benchmark-owned Chrome processes (macOS/Linux)."""
import subprocess
import time


def cpu_seconds(value):
    """ps time: [days-]hours:minutes:seconds or minutes:seconds.fraction."""
    days = 0
    if "-" in value:
        day, value = value.split("-", 1)
        days = int(day)
    parts = value.split(":")
    if len(parts) not in (2, 3):
        raise ValueError(f"Invalid ps CPU time: {value}")
    total = 0.0
    for part in parts:
        total = total * 60 + float(part)
    return days * 86400 + total


def chrome_processes(text, parent):
    rows = {}
    for line in text.splitlines():
        fields = line.split(None, 3)
        if len(fields) == 4:
            pid, ppid, cpu, command = fields
            rows[int(pid)] = (int(ppid), cpu_seconds(cpu), command.lower())
    descendants = {parent}
    while True:
        expanded = descendants | {pid for pid, row in rows.items() if row[0] in descendants}
        if expanded == descendants:
            break
        descendants = expanded
    return {pid: row[1] for pid, row in rows.items()
            if pid != parent and pid in descendants
            and ("chrome" in row[2] or "chromium" in row[2])}


class CPUUsage:
    def __init__(self):
        self.previous = {}
        self.started = None
        self.last = None
        self.samples = []

    def observe(self, now, processes):
        # A newly observed process establishes a baseline: its startup time is
        # not charged to an interval in which it may not yet have existed.
        if self.started is None:
            if not processes:
                return
            self.started = now
        elapsed = now - self.last if self.last is not None else 0
        delta = sum(max(0, cpu - self.previous[pid]) for pid, cpu in processes.items()
                    if pid in self.previous)
        if elapsed > 0 and (processes or self.previous):
            self.samples.append({"elapsedSeconds": now - self.started,
                                 "intervalSeconds": elapsed, "cpuSeconds": delta,
                                 "cpuPercent": 100 * delta / elapsed,
                                 "processes": len(processes)})
        self.previous = processes
        self.last = now

    def report(self):
        if not self.samples:
            raise RuntimeError("No Chrome CPU intervals captured")
        duration = sum(row["intervalSeconds"] for row in self.samples)
        cpu = sum(row["cpuSeconds"] for row in self.samples)
        return {"cpuSeconds": cpu, "cpuObservedSeconds": duration,
                "cpuAveragePercent": 100 * cpu / duration,
                "cpuPeakSamplePercent": max(row["cpuPercent"] for row in self.samples),
                "samples": self.samples}


def run_sampled(args, *, timeout, cpu_output, **kwargs):
    """Run a test binary, sampling only its Chrome descendants once per second."""
    import json
    usage = CPUUsage()
    with subprocess.Popen(args, **kwargs) as process:
        deadline = time.monotonic() + timeout
        try:
            while process.poll() is None:
                snapshot = subprocess.run(["ps", "-axo", "pid=,ppid=,time=,comm="],
                                          check=True, capture_output=True, text=True, timeout=5)
                usage.observe(time.monotonic(), chrome_processes(snapshot.stdout, process.pid))
                remaining = deadline - time.monotonic()
                if remaining <= 0:
                    raise subprocess.TimeoutExpired(args, timeout)
                try:
                    process.wait(timeout=min(1, remaining))
                except subprocess.TimeoutExpired:
                    pass
        finally:
            if process.poll() is None:
                process.kill()
                process.wait()
            cpu_output.write_text(json.dumps({"samples": usage.samples}, indent=2) + "\n")
    report = usage.report()
    cpu_output.write_text(json.dumps(report, indent=2) + "\n")
    return subprocess.CompletedProcess(args, process.returncode), report
